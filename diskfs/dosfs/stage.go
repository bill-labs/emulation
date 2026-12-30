// SPDX-License-Identifier: GPL-3.0-or-later

package dosfs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"go.one-one.info/emulation/diskfs"
)

// openTemporary reserves an exclusive 8.3 sibling for a staged write.
func (f *Files) openTemporary(ctx context.Context, drive int, target string, opts diskfs.OpenOptions) (string, diskfs.Handle, error) {
	opts.Flags |= diskfs.OpenWrite | diskfs.OpenCreate | diskfs.OpenExclusive
	for range 16 {
		var token [3]byte
		rand.Read(token[:])
		name := path.Join(path.Dir(target), fmt.Sprintf("VS%X.TMP", token))
		if strings.EqualFold(name, target) {
			continue
		}
		h, err := f.Open(ctx, drive, name, opts)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return name, h, nil
	}
	return "", nil, errors.New("No free temporary filename")
}

// Publish renames a closed file on the same drive, preserving a long backing
// name when replacing a DOS alias. A changed destination invalidates consent.
func (f *Files) Publish(ctx context.Context, drive int, source, target string, expected diskfs.Info, previous *diskfs.Info) error {
	return f.publish(ctx, drive, source, target, previous, func() error {
		return f.CheckFileVersion(ctx, drive, source, expected)
	})
}

// seal performs the last identity check and closes a staging handle after
// validating the destination. An in-place MOVE checks the original name at the same point.
func (f *Files) publish(ctx context.Context, drive int, source, target string, previous *diskfs.Info, seal func() error) error {
	info, err := f.Stat(ctx, drive, target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if (err == nil) != (previous != nil) || previous != nil && !SameFileVersion(info, *previous) {
		return errors.New("destination changed during transfer")
	}
	if previous != nil {
		if err := f.CheckCopyTarget(ctx, &CopySource{Drive: drive, Name: source}, drive, target, info); err != nil {
			return err
		}
	}
	view, old, err := f.at(ctx, drive, source)
	if err != nil {
		return err
	}
	_, next, err := f.at(ctx, drive, target)
	if err != nil {
		return err
	}
	if seal != nil {
		if err := seal(); err != nil {
			return err
		}
	}
	if previous == nil {
		return view.Rename(ctx, old, next)
	}
	return view.Replace(ctx, old, next)
}

// StagedWrite owns an exclusive sibling until Commit or Abort. The guest
// writes only through Handle. All methods run on the serialized volume lane.
type StagedWrite struct {
	files        *Files
	drive        int
	medium       copyMedium
	name, target string
	previous     *diskfs.Info
	handle       diskfs.Handle
}

func (s *StagedWrite) Handle() diskfs.Handle { return s.handle }

// Stage creates a sibling with the supplied target snapshot. Nil means the
// target must still be absent at publication.
func (f *Files) Stage(ctx context.Context, drive int, target string, previous *diskfs.Info, options diskfs.OpenOptions) (*StagedWrite, error) {
	if previous != nil {
		snapshot := *previous
		previous = &snapshot
	}
	name, h, err := f.openTemporary(ctx, drive, target, options)
	if err != nil {
		return nil, err
	}
	return &StagedWrite{files: f, drive: drive, medium: f.copyMedium(drive), name: name, target: target, previous: previous, handle: h}, nil
}

// BeginSave snapshots a single named output and checks open/read-only files
// before allocating space. It never interprets a directory as a filename.
func (f *Files) BeginSave(ctx context.Context, drive int, target string) (*StagedWrite, error) {
	opts := diskfs.OpenOptions{Mode: 0o666}
	info, err := f.Stat(ctx, drive, target)
	if errors.Is(err, fs.ErrNotExist) {
		return f.Stage(ctx, drive, target, nil, opts)
	}
	if err != nil {
		return nil, err
	}
	if err = f.CheckCopyTarget(ctx, nil, drive, target, info); err != nil {
		return nil, err
	}
	opts.Mode = info.Mode.Perm()
	return f.Stage(ctx, drive, target, &info, opts)
}

func (s *StagedWrite) current() bool { return s.files.copyMedium(s.drive) == s.medium }

// Compare two live objects. A historical inode, timestamp or DOS spelling
// cannot prove ownership of a directory entry on a shared volume.
func (s *StagedWrite) seal(ctx context.Context) (snapshot *diskfs.Info, err error) {
	h := s.handle
	s.handle = nil
	defer func() { err = errors.Join(err, h.Close()) }()
	if !s.current() {
		return nil, diskfs.ErrMediaChanged
	}
	current, err := s.files.Open(ctx, s.drive, s.name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, current.Close()) }()
	same, err := SameObject(ctx, h, current)
	if err != nil {
		return nil, err
	}
	if !same {
		return nil, errors.New("staging file replaced during write")
	}
	info, err := current.Stat(ctx)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// FAT and Windows require closed handles before renaming or unlinking.
// This additional version check detects changes across Close and failed
// namespace operations. It cannot replace the two-live-handle test above.
func (s *StagedWrite) checkSealed(ctx context.Context, proof *diskfs.Info) error {
	if !s.current() {
		return diskfs.ErrMediaChanged
	}
	info, err := s.files.Stat(ctx, s.drive, s.name)
	if err != nil {
		return err
	}
	if !SameFileVersion(info, *proof) {
		return errors.New("staging file changed after close")
	}
	return nil
}

func (s *StagedWrite) discard(ctx context.Context, proof *diskfs.Info) error {
	if proof == nil || !s.current() {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.checkSealed(ctx, proof); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return s.files.Remove(ctx, s.drive, s.name, false)
}

// Abort never unlinks a replacement file. A missing or unprovable entry
// is left alone even if this means retaining an orphan on the original disk.
func (s *StagedWrite) Abort(ctx context.Context) error {
	if s == nil || s.handle == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if !s.current() {
		h := s.handle
		s.handle = nil
		return h.Close()
	}
	proof, err := s.seal(ctx)
	return errors.Join(err, s.discard(ctx, proof))
}

// Commit flushes the file and applies metadata to the retained object. Always
// consumes the handle, including on failure. Abort is safe after Commit.
func (s *StagedWrite) Commit(ctx context.Context, attrs diskfs.AttrUpdate) error {
	return s.commit(ctx, attrs, nil)
}

func (s *StagedWrite) commit(ctx context.Context, attrs diskfs.AttrUpdate, check func(context.Context) error) (err error) {
	if s.handle == nil {
		return fs.ErrClosed
	}
	defer func() { err = errors.Join(err, s.Abort(ctx)) }()
	if !s.current() {
		return diskfs.ErrMediaChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.handle.Sync(ctx); err != nil {
		return err
	}
	if attrs != (diskfs.AttrUpdate{}) {
		setter, ok := s.handle.(diskfs.HandleAttrSetter)
		if !ok {
			return diskfs.ErrNotSupported
		}
		if err := setter.SetAttr(ctx, attrs); err != nil {
			return err
		}
	}
	var proof *diskfs.Info
	err = s.files.publish(ctx, s.drive, s.name, s.target, s.previous, func() error {
		if check != nil {
			if err := check(ctx); err != nil {
				return err
			}
		}
		var sealErr error
		proof, sealErr = s.seal(ctx)
		if sealErr != nil {
			return sealErr
		}
		return s.checkSealed(ctx, proof)
	})
	if err != nil {
		return errors.Join(err, s.discard(ctx, proof))
	}
	return nil
}

// WriteFull treats a short successful write as a failure.
func WriteFull(h diskfs.Handle, data []byte, off int64) error {
	n, err := h.WriteAt(data, off)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// WriteFile stages an in-memory payload and publishes it only after success.
func (s *StagedWrite) WriteFile(ctx context.Context, data []byte, attrs diskfs.AttrUpdate) error {
	if s.handle == nil {
		return fs.ErrClosed
	}
	if err := WriteFull(s.handle, data, 0); err != nil {
		return errors.Join(err, s.Abort(ctx))
	}
	return s.Commit(ctx, attrs)
}
