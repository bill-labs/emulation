package hostfs

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"go.one-one.info/emulation/diskfs"
)

// Directory exposes a host directory as a DOS drive backing. All path
// resolution is confined by os.Root, including symlink traversal.
type Directory struct {
	root *os.Root
}

func (v *Directory) FreeBytes(ctx context.Context) (uint64, error) {
	return v.space(ctx, false)
}

func (v *Directory) TotalBytes(ctx context.Context) (uint64, error) {
	return v.space(ctx, true)
}

func (v *Directory) space(ctx context.Context, total bool) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	directory, err := v.root.Open(".")
	if err != nil {
		return 0, err
	}
	bytes, err := hostSpace(directory, total)
	return bytes, errors.Join(err, directory.Close())
}

// Open opens root as a confined writable host directory.
func Open(root string) (*Directory, error) {
	if root == "" {
		return nil, diskfs.ErrInvalidArgument
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	rootHandle, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &Directory{root: rootHandle}, nil
}

func (v *Directory) hostName(name string) (string, error) {
	if name == "" || name[0] != '/' {
		return "", diskfs.ErrInvalidPath
	}
	clean := path.Clean(name)
	if clean == "/" {
		return ".", nil
	}
	return clean[1:], nil
}

// hostEntryType maps a host file mode to exactly one entry type. Only a regular
// file is seekable; an irregular host entry is published as a non-seekable
// regular node.
func hostEntryType(mode fs.FileMode) diskfs.EntryType {
	switch {
	case mode&fs.ModeSymlink != 0:
		return diskfs.TypeSymlink
	case mode.IsDir():
		return diskfs.TypeDirectory
	case mode&fs.ModeNamedPipe != 0:
		return diskfs.TypeFIFO
	case mode&fs.ModeSocket != 0:
		return diskfs.TypeSocket
	case mode&fs.ModeCharDevice != 0:
		return diskfs.TypeCharacterDevice
	case mode&fs.ModeDevice != 0:
		return diskfs.TypeBlockDevice
	case mode&fs.ModeIrregular != 0:
		return diskfs.TypeRegular
	default:
		return diskfs.TypeRegular | diskfs.TypeSeekable
	}
}

func infoFromOS(info fs.FileInfo) diskfs.Info {
	result := diskfs.Info{Name: info.Name(), Type: hostEntryType(info.Mode()), Mode: info.Mode(), Size: uint64(info.Size()), ModTime: info.ModTime()}
	if info.Mode().Perm()&0o222 == 0 {
		result.Attributes |= diskfs.AttributeReadOnly
	}
	applyHostMetadata(info, &result)
	return result
}

// Stat returns metadata for a path within the confined root. Like every
// volume, it describes a final symbolic link itself rather than its target;
// Open and ReadDir follow links, confined by os.Root.
func (v *Directory) Stat(_ context.Context, path string) (diskfs.Info, error) {
	hostPath, err := v.hostName(path)
	if err != nil {
		return diskfs.Info{}, err
	}
	info, err := v.root.Lstat(hostPath)
	if err != nil {
		return diskfs.Info{}, err
	}
	result := infoFromOS(info)
	if err := applyHostEntryIdentity(v.root, hostPath, &result); err != nil {
		return diskfs.Info{}, err
	}
	return result, nil
}

func openMode(options diskfs.OpenOptions) (int, error) {
	flags := options.Flags
	var osFlags int
	switch flags & (diskfs.OpenRead | diskfs.OpenWrite) {
	case diskfs.OpenRead:
		osFlags = os.O_RDONLY
	case diskfs.OpenWrite:
		osFlags = os.O_WRONLY
	case diskfs.OpenRead | diskfs.OpenWrite:
		osFlags = os.O_RDWR
	default:
		return 0, diskfs.ErrInvalidArgument
	}
	if flags&diskfs.OpenCreate != 0 {
		osFlags |= os.O_CREATE
	}
	if flags&diskfs.OpenExclusive != 0 {
		osFlags |= os.O_EXCL
	}
	if flags&diskfs.OpenTruncate != 0 {
		osFlags |= os.O_TRUNC
	}
	if flags&diskfs.OpenAlwaysAppend != 0 {
		osFlags |= os.O_APPEND
	}
	return osFlags, nil
}

// Open opens a file or a synthetic directory stream within the confined root.
func (v *Directory) Open(_ context.Context, path string, options diskfs.OpenOptions) (diskfs.Handle, error) {
	hostPath, err := v.hostName(path)
	if err != nil {
		return nil, err
	}
	info, err := v.root.Stat(hostPath)
	if err == nil && info.IsDir() {
		if options.Flags&diskfs.OpenDirectory == 0 || options.Flags&(diskfs.OpenWrite|diskfs.OpenCreate|diskfs.OpenExclusive|diskfs.OpenTruncate|diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0 {
			return nil, fs.ErrInvalid
		}
		directory, openErr := v.root.Open(hostPath)
		if openErr != nil {
			return nil, openErr
		}
		entries, readErr := directory.ReadDir(-1)
		directoryInfo := infoFromOS(info)
		identityErr := applyHostOpenFileMetadata(directory, &directoryInfo)
		closeErr := directory.Close()
		if readErr != nil {
			return nil, readErr
		}
		if identityErr != nil {
			return nil, identityErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		var data []byte
		for _, entry := range entries {
			if !utf8.ValidString(entry.Name()) {
				continue
			}
			data = append(data, entry.Name()...)
			data = append(data, '\r')
		}
		return &hostDirectoryHandle{data: data, info: directoryInfo}, nil
	}
	if err != nil {
		if options.Flags&diskfs.OpenCreate == 0 {
			return nil, err
		}
	} else if options.Flags&diskfs.OpenDirectory != 0 || !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	flags, err := openMode(options)
	if err != nil {
		return nil, err
	}
	mode := options.Mode
	if mode == 0 {
		mode = 0o666
	}
	file, err := v.root.OpenFile(hostPath, flags, mode)
	if err != nil {
		return nil, err
	}
	handle := &hostHandle{
		file: file, writable: options.Flags.Writable(),
		alwaysAppend: options.Flags&diskfs.OpenAlwaysAppend != 0,
	}
	if options.Flags&diskfs.OpenAppend != 0 && !handle.alwaysAppend {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	return handle, nil
}

// ReadDir returns one eager snapshot of a host directory.
func (v *Directory) ReadDir(_ context.Context, path string) ([]diskfs.DirEntry, error) {
	hostPath, err := v.hostName(path)
	if err != nil {
		return nil, err
	}
	directory, err := v.root.Open(hostPath)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	entries, err := directory.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	result := make([]diskfs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if !utf8.ValidString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		entryInfo := infoFromOS(info)
		if err := applyHostEntryIdentity(v.root, filepath.Join(hostPath, entry.Name()), &entryInfo); err != nil {
			return nil, err
		}
		result = append(result, diskfs.DirEntry{Name: entry.Name(), Info: entryInfo})
	}
	return result, nil
}

// Mkdir creates one directory within the confined root.
func (v *Directory) Mkdir(_ context.Context, path string, mode fs.FileMode) error {
	hostPath, err := v.hostName(path)
	if err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o777
	}
	return v.root.Mkdir(hostPath, mode)
}

// Remove deletes a file or, when directory is true, an empty directory. A
// symbolic link is a non-directory: the link itself is removed whatever its
// target is, including a missing or unreachable one.
func (v *Directory) Remove(_ context.Context, path string, directory bool) error {
	hostPath, err := v.hostName(path)
	if err != nil {
		return err
	}
	info, err := v.root.Lstat(hostPath)
	if err != nil {
		return err
	}
	if info.IsDir() != directory {
		return fs.ErrInvalid
	}
	return v.root.Remove(hostPath)
}

// Readlink returns a symbolic link's target as stored on the host. A target
// is returned only when it names a node inside this volume: an absolute host
// path, or a relative one climbing above the volume root, has no meaning in
// the portable namespace and reports diskfs.ErrInvalidPath instead of a path that a
// caller would resolve against the wrong root.
func (v *Directory) Readlink(_ context.Context, name string) (string, error) {
	hostPath, err := v.hostName(name)
	if err != nil {
		return "", err
	}
	target, err := v.root.Readlink(hostPath)
	if err != nil {
		return "", err
	}
	portable := filepath.ToSlash(target)
	if filepath.IsAbs(target) || path.IsAbs(portable) || filepath.VolumeName(target) != "" {
		return "", diskfs.ErrInvalidPath
	}
	if escapesRoot(path.Dir(path.Clean(name)), portable) {
		return "", diskfs.ErrInvalidPath
	}
	return portable, nil
}

// escapesRoot reports whether walking target's components from the absolute
// directory parent ever climbs above "/".
func escapesRoot(parent, target string) bool {
	depth := 0
	for _, part := range strings.Split(strings.Trim(parent, "/"), "/") {
		if part != "" {
			depth++
		}
	}
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// Rename moves a node within the same confined root.
func (v *Directory) Rename(_ context.Context, oldPath, newPath string) error {
	oldHost, err := v.hostName(oldPath)
	if err != nil {
		return err
	}
	newHost, err := v.hostName(newPath)
	if err != nil {
		return err
	}
	return v.root.Rename(oldHost, newHost)
}

// SetAttr applies the host-supported subset of an attribute update.
func (v *Directory) SetAttr(ctx context.Context, path string, update diskfs.AttrUpdate) error {
	hostPath, err := v.hostName(path)
	if err != nil {
		return err
	}
	if handled, err := setHostPathAttributes(ctx, v.root, hostPath, update); handled {
		return err
	}
	if update.CreateTime != nil || update.Attributes != nil && *update.Attributes&^diskfs.AttributeReadOnly != 0 {
		return diskfs.ErrNotSupported
	}
	if update.Mode != nil || update.Attributes != nil {
		info, err := v.root.Stat(hostPath)
		if err != nil {
			return err
		}
		mode := info.Mode()
		if update.Mode != nil {
			mode = mode&fs.ModeType | update.Mode.Perm()
		}
		if update.Attributes != nil {
			if *update.Attributes&diskfs.AttributeReadOnly != 0 {
				mode &^= 0o222
			} else {
				mode |= 0o200
			}
		}
		if err := v.root.Chmod(hostPath, mode); err != nil {
			return err
		}
	}
	if update.UID != nil || update.GID != nil {
		uid, gid := -1, -1
		if update.UID != nil {
			uid = int(*update.UID)
		}
		if update.GID != nil {
			gid = int(*update.GID)
		}
		if err := v.root.Chown(hostPath, uid, gid); err != nil {
			return err
		}
	}
	if update.Size != nil {
		if *update.Size > uint64(^uint64(0)>>1) {
			return fs.ErrInvalid
		}
		file, err := v.root.OpenFile(hostPath, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		err = file.Truncate(int64(*update.Size))
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if update.AccessTime != nil || update.ModTime != nil {
		info, err := v.root.Stat(hostPath)
		if err != nil {
			return err
		}
		access := hostAccessTime(info)
		modified := info.ModTime()
		if update.AccessTime != nil {
			access = *update.AccessTime
		}
		if update.ModTime != nil {
			modified = *update.ModTime
		}
		if err := v.root.Chtimes(hostPath, access, modified); err != nil {
			return err
		}
	}
	return nil
}

// Close releases the confined root handle.
func (v *Directory) Close(context.Context) error { return v.root.Close() }

type hostHandle struct {
	file         *os.File
	writable     bool
	alwaysAppend bool
}

func (h *hostHandle) ReadAt(buffer []byte, offset int64) (int, error) {
	return h.file.ReadAt(buffer, offset)
}

func (h *hostHandle) WriteAt(buffer []byte, offset int64) (int, error) {
	if h.alwaysAppend {
		return h.file.Write(buffer)
	}
	return h.file.WriteAt(buffer, offset)
}

func (h *hostHandle) Stat(context.Context) (diskfs.Info, error) {
	info, err := h.file.Stat()
	if err != nil {
		return diskfs.Info{}, err
	}
	result := infoFromOS(info)
	if err := applyHostOpenFileMetadata(h.file, &result); err != nil {
		return diskfs.Info{}, err
	}
	return result, nil
}

func (h *hostHandle) Truncate(_ context.Context, size uint64) error {
	if size > uint64(^uint64(0)>>1) {
		return fs.ErrInvalid
	}
	return h.file.Truncate(int64(size))
}

func (h *hostHandle) Sync(context.Context) error {
	if runtime.GOOS == "windows" && !h.writable {
		// FlushFileBuffers requires GENERIC_WRITE. A read-only data handle
		// has no buffered writes of its own to flush.
		raw, err := h.file.SyscallConn()
		if err != nil {
			return err
		}
		return raw.Control(func(uintptr) {})
	}
	return h.file.Sync()
}

func (h *hostHandle) SetAttr(ctx context.Context, update diskfs.AttrUpdate) error {
	if ctx == nil {
		return diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if update.CreateTime != nil {
		return diskfs.ErrNotSupported
	}
	if err := validateHostAttributes(update.Attributes); err != nil {
		return err
	}
	// Validate times before applying any selected mutation.
	if err := validateHostHandleTimes(update); err != nil {
		return err
	}
	if update.Size != nil && *update.Size > uint64(^uint64(0)>>1) {
		return diskfs.ErrInvalidArgument
	}
	if err := setHostModeAndAttributes(h.file, update); err != nil {
		return err
	}
	if update.UID != nil || update.GID != nil {
		uid, gid := -1, -1
		if update.UID != nil {
			uid = int(*update.UID)
		}
		if update.GID != nil {
			gid = int(*update.GID)
		}
		if err := h.file.Chown(uid, gid); err != nil {
			return err
		}
	}
	if update.Size != nil {
		if err := h.Truncate(ctx, *update.Size); err != nil {
			return err
		}
	}
	return setHostHandleTimes(h.file, update)
}
func (h *hostHandle) Close() error { return h.file.Close() }

var _ diskfs.Handle = (*hostHandle)(nil)

type hostDirectoryHandle struct {
	data []byte
	info diskfs.Info
}

func (h *hostDirectoryHandle) ReadAt(buffer []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, diskfs.ErrInvalidArgument
	}
	if len(buffer) == 0 {
		return 0, nil
	}
	if offset >= int64(len(h.data)) {
		return 0, io.EOF
	}
	n := copy(buffer, h.data[offset:])
	if n != len(buffer) {
		return n, io.EOF
	}
	return n, nil
}

func (*hostDirectoryHandle) WriteAt([]byte, int64) (int, error) { return 0, diskfs.ErrReadOnly }
func (h *hostDirectoryHandle) Stat(context.Context) (diskfs.Info, error) {
	return h.info, nil
}
func (*hostDirectoryHandle) Truncate(context.Context, uint64) error { return diskfs.ErrReadOnly }
func (*hostDirectoryHandle) Sync(context.Context) error             { return nil }
func (*hostDirectoryHandle) Close() error                           { return nil }

var _ diskfs.Handle = (*hostDirectoryHandle)(nil)
