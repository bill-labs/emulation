package dosfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"path"
	"slices"

	"go.one-one.info/emulation/diskfs"
)

// ErrSourceChanged invalidates a transfer when an input no longer matches.
var ErrSourceChanged = errors.New("source changed during transfer")
var ErrCopyToSelf = errors.New("Cannot copy file onto itself")

// CopyBlockSize bounds host work between guest cancellation points.
const CopyBlockSize = 64 << 10

// CopySource names a resolved DOS file. Text stops at the DOS EOF byte.
type CopySource struct {
	Drive int
	Name  string
	Text  bool
}

// CopyOptions describes the target observed by the caller before any prompt.
// A nil Previous requires an absent target. Verify reads back each written block and
// reopens all inputs to verify their contents before publication.
type CopyOptions struct {
	Previous     *diskfs.Info
	Verify       bool
	TextEOF      bool
	PreserveTime bool
	Move         bool                    // Remove the verified source after publication.
	CheckSource  func(diskfs.Info) error // Optional selection rule, evaluated after opening each input.
}

// SameFileVersion compares a directory snapshot with the current file.
func SameFileVersion(a, b diskfs.Info) bool {
	return a.Type == b.Type && a.Device == b.Device && a.Inode == b.Inode &&
		a.FATStartCluster == b.FATStartCluster && a.Size == b.Size && a.Attributes == b.Attributes &&
		a.ModTime.Equal(b.ModTime) && a.ChangeTime.Equal(b.ChangeTime)
}

// CheckFileVersion verifies the current DOS binding, including changes made
// by another process while the shell was waiting for confirmation.
func (f *Files) CheckFileVersion(ctx context.Context, drive int, name string, previous diskfs.Info) error {
	info, err := f.Stat(ctx, drive, name)
	if err != nil {
		return err
	}
	if !SameFileVersion(info, previous) {
		return ErrSourceChanged
	}
	return nil
}

// CheckCopyTarget checks a regular destination and, for single-file copies,
// rejects aliases and hard links to the source before creating a temporary file.
func (f *Files) CheckCopyTarget(ctx context.Context, source *CopySource, drive int, name string, info diskfs.Info) (err error) {
	if info.Type&diskfs.TypeRegular == 0 {
		return errors.New("Destination is not a regular file")
	}
	target, err := f.Open(ctx, drive, name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, target.Close()) }()
	if source != nil {
		input, err := f.Open(ctx, source.Drive, source.Name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, input.Close()) }()
		same, err := SameObject(ctx, input, target)
		if err != nil {
			return err
		}
		if same {
			return ErrCopyToSelf
		}
	}
	if info.Attributes&diskfs.AttributeReadOnly != 0 {
		return fs.ErrPermission
	}
	return f.CheckOpen(ctx, target, nil, 0)
}

// A logical drive can be reassigned to a different volume with the same
// revision. Never use a staged name through such a reassignment.
type copyMedium struct {
	physical int
	revision uint64
}

func (f *Files) copyMedium(drive int) copyMedium {
	return copyMedium{f.PhysicalDrive(drive), f.VolumeRevision(drive)}
}

type copySnapshot struct {
	info   diskfs.Info
	digest [sha256.Size]byte
}

// CopyJob runs on the Files owner's serialized I/O lane. Always call Abort
// on cancellation or failure. The target is published only on the last step.
type CopyJob struct {
	files                     *Files
	sources                   []CopySource
	drive                     int
	target                    string
	opts                      CopyOptions
	input                     diskfs.Handle
	output                    *StagedWrite
	index                     int
	inputOffset, outputOffset int64
	snapshots                 []copySnapshot
	digest                    hash.Hash
	rechecking                bool
	buffer, verify            []byte
	media                     map[int]copyMedium
}

func (j *CopyJob) SourceIndex() int { return j.index }

// BeginCopy creates an unpublished sibling for one file or a concatenation.
func (f *Files) BeginCopy(ctx context.Context, sources []CopySource, drive int, target string, opts CopyOptions) (*CopyJob, error) {
	if len(sources) == 0 || opts.Move && (len(sources) != 1 || sources[0].Text || opts.TextEOF) {
		return nil, diskfs.ErrInvalidArgument
	}
	if opts.Previous != nil {
		snapshot := *opts.Previous
		opts.Previous = &snapshot
	}
	j := &CopyJob{
		files: f, sources: slices.Clone(sources), drive: drive, target: target, opts: opts,
		snapshots: make([]copySnapshot, len(sources)),
		media:     map[int]copyMedium{drive: f.copyMedium(drive)},
	}
	for _, src := range sources {
		j.media[src.Drive] = f.copyMedium(src.Drive)
	}
	if opts.Previous != nil {
		var source *CopySource
		if len(sources) == 1 {
			source = &sources[0]
		}
		if err := f.CheckCopyTarget(ctx, source, drive, target, *opts.Previous); err != nil {
			return nil, err
		}
	}
	options := diskfs.OpenOptions{Mode: 0o666}
	if opts.Previous != nil {
		options.Mode = opts.Previous.Mode.Perm()
	}
	if opts.Verify {
		j.digest = sha256.New()
		options.Flags = diskfs.OpenRead
		j.verify = make([]byte, CopyBlockSize)
	}
	if err := j.openInput(ctx); err != nil {
		return nil, errors.Join(err, j.Abort(ctx))
	}
	var err error
	j.output, err = f.Stage(ctx, drive, target, opts.Previous, options)
	if err != nil {
		return nil, errors.Join(err, j.Abort(ctx))
	}
	j.buffer = make([]byte, CopyBlockSize)
	return j, nil
}

func (j *CopyJob) openInput(ctx context.Context) error {
	src := j.sources[j.index]
	j.inputOffset = 0
	var err error
	j.input, err = j.files.Open(ctx, src.Drive, src.Name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	if err != nil {
		return err
	}
	info, err := j.input.Stat(ctx)
	if err != nil {
		return err
	}
	if info.Type&diskfs.TypeRegular == 0 {
		return diskfs.ErrInvalidArgument
	}
	if j.digest != nil {
		j.digest.Reset()
	}
	if j.rechecking {
		return j.checkInput(info)
	}
	if j.opts.CheckSource != nil {
		if err := j.opts.CheckSource(info); err != nil {
			return err
		}
	}
	j.snapshots[j.index].info = info
	return nil
}

func (j *CopyJob) checkInput(info diskfs.Info) error {
	if !SameFileVersion(info, j.snapshots[j.index].info) {
		return ErrSourceChanged
	}
	return nil
}

// Step transfers at most one data block. The caller schedules the next step.
func (j *CopyJob) Step(ctx context.Context) (bool, error) {
	if j.output == nil || j.input == nil {
		return false, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for drive, rev := range j.media {
		if j.files.copyMedium(drive) != rev {
			return false, diskfs.ErrMediaChanged
		}
	}
	n, err := j.input.ReadAt(j.buffer, j.inputOffset)
	// ReaderAt reports a clean short final block with io.EOF. A joined
	// EOF and I/O failure must still abort the transfer.
	if err != nil && err != io.EOF {
		return false, err
	}
	// EOF after a concurrent truncation must not publish a partial file.
	if err == io.EOF && uint64(j.inputOffset)+uint64(n) < j.snapshots[j.index].info.Size {
		return false, io.ErrUnexpectedEOF
	}
	if j.sources[j.index].Text {
		if end := bytes.IndexByte(j.buffer[:n], 0x1a); end >= 0 {
			n, err = end, io.EOF
		}
	}
	if n > 0 {
		if j.digest != nil {
			_, _ = j.digest.Write(j.buffer[:n])
		}
		if !j.rechecking {
			if writeErr := j.write(ctx, j.buffer[:n]); writeErr != nil {
				return false, writeErr
			}
		}
		j.inputOffset += int64(n)
		if uint64(j.inputOffset) == j.snapshots[j.index].info.Size {
			// A full last block need not be followed by an empty I/O turn.
			err = io.EOF
		}
	} else if err == nil {
		return false, io.ErrNoProgress
	}
	if err == nil {
		return false, nil
	}
	info, statErr := j.input.Stat(ctx)
	if statErr == nil {
		statErr = j.checkInput(info)
	}
	if statErr != nil {
		return false, statErr
	}
	// A move keeps the final input open until the verified name is removed.
	anotherPass := j.opts.Verify && !j.rechecking
	if !j.opts.Move || anotherPass {
		err = j.input.Close()
		j.input = nil
		if err != nil {
			return false, err
		}
	}
	if j.digest != nil {
		var digest [sha256.Size]byte
		j.digest.Sum(digest[:0])
		if j.rechecking {
			if digest != j.snapshots[j.index].digest {
				return false, ErrSourceChanged
			}
		} else {
			j.snapshots[j.index].digest = digest
		}
	}
	j.index++
	if j.index < len(j.sources) {
		return false, j.openInput(ctx)
	}
	// FAT timestamps can cover many writes, and shared folders may return
	// cached metadata. Reopen each name after the last input, including earlier
	// members of a concatenation. Keep the same one-block scheduling budget.
	if anotherPass {
		j.rechecking = true
		j.index = 0
		return false, j.openInput(ctx)
	}
	if j.opts.TextEOF {
		if err := j.write(ctx, []byte{0x1a}); err != nil {
			return false, err
		}
	}
	attrs, err := j.copyAttributes(ctx)
	if err != nil {
		return false, err
	}
	err = j.output.commit(ctx, attrs, j.checkSources)
	j.output = nil
	if err != nil {
		return false, err
	}
	if j.opts.Move {
		src := j.sources[0]
		err = j.files.RemoveRetained(ctx, src.Drive, src.Name, j.input, &j.snapshots[0].info)
		j.input = nil
		if err != nil {
			return false, fmt.Errorf("copied, source cleanup failed: %w", err)
		}
	}
	return true, nil
}

// A previous member can change while a later one is being verified.
func (j *CopyJob) checkSources(ctx context.Context) error {
	for i, src := range j.sources {
		if err := j.files.CheckFileVersion(ctx, src.Drive, src.Name, j.snapshots[i].info); err != nil {
			j.index = i
			return err
		}
	}
	return nil
}

func (j *CopyJob) write(ctx context.Context, data []byte) error {
	if err := WriteFull(j.output.Handle(), data, j.outputOffset); err != nil {
		return err
	}
	n := len(data)
	if j.verify != nil {
		if err := j.output.Handle().Sync(ctx); err != nil {
			return err
		}
		check := j.verify[:n]
		read, err := j.output.Handle().ReadAt(check, j.outputOffset)
		if err != nil {
			return err
		}
		if read != n {
			return io.ErrUnexpectedEOF
		}
		if !bytes.Equal(check, data) {
			return errors.New("write verification failed")
		}
	}
	j.outputOffset += int64(n)
	return nil
}

func (j *CopyJob) copyAttributes(ctx context.Context) (diskfs.AttrUpdate, error) {
	if j.opts.Move || j.opts.Previous == nil && !j.opts.PreserveTime {
		return diskfs.AttrUpdate{}, nil
	}
	var update diskfs.AttrUpdate
	if old := j.opts.Previous; old != nil {
		mode := old.Mode.Perm()
		update.Mode = &mode
		if _, err := j.files.FATGeometry(ctx, j.drive); err == nil {
			attrs := old.Attributes | diskfs.AttributeArchive
			update.Attributes = &attrs
		} else if !errors.Is(err, diskfs.ErrNotSupported) {
			return diskfs.AttrUpdate{}, err
		}
	}
	if j.opts.PreserveTime {
		update.ModTime = &j.snapshots[0].info.ModTime
	}
	return update, nil
}

// Abort closes retained handles and removes only the original medium's staging file.
func (j *CopyJob) Abort(ctx context.Context) (err error) {
	if j.input != nil {
		err = j.input.Close()
		j.input = nil
	}
	if j.output != nil {
		err = errors.Join(err, j.output.Abort(ctx))
		j.output = nil
	}
	return err
}

// StartCopy resolves a single DOS destination, including directory targets.
func (f *Files) StartCopy(ctx context.Context, sourceDrive int, source string, targetDrive int, target string, verify bool) (*CopyJob, error) {
	info, err := f.Stat(ctx, targetDrive, target)
	if err == nil && info.IsDir() {
		target = path.Join(target, path.Base(source))
		info, err = f.Stat(ctx, targetDrive, target)
	}
	opts := CopyOptions{Verify: verify}
	if err == nil {
		opts.Previous = &info
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return f.BeginCopy(ctx, []CopySource{{Drive: sourceDrive, Name: source}}, targetDrive, target, opts)
}

// Copy runs the same job synchronously for callers without an I/O scheduler.
func (f *Files) Copy(ctx context.Context, sourceDrive int, source string, targetDrive int, target string) (err error) {
	j, err := f.StartCopy(ctx, sourceDrive, source, targetDrive, target, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, j.Abort(ctx)) }()
	for {
		done, err := j.Step(ctx)
		if err != nil || done {
			return err
		}
	}
}
