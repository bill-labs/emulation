// SPDX-License-Identifier: GPL-3.0-or-later

package shortview

import (
	"context"
	"io/fs"
	"strings"
	"sync/atomic"

	"go.one-one.info/emulation/diskfs"
)

// RootFile holds immutable contents for a named DOS root entry.
type RootFile struct {
	name string
	data string
}

func NewRootFile(name, data string) *RootFile {
	return &RootFile{name: name, data: data}
}

// AddRootFile reserves the DOS alias until the entry is removed. An underlying
// file mapped to that alias remains intact and keeps its alias.
func (view *View) AddRootFile(file *RootFile) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	alias, err := view.generator.Parse(file.name)
	if err != nil {
		return diskfs.ErrInvalidName
	}
	if _, exists := view.rootFiles[alias]; exists {
		return fs.ErrExist
	}
	view.rootFiles[alias] = file
	return nil
}

func (view *View) RemoveRootFile(file *RootFile) {
	view.mu.Lock()
	defer view.mu.Unlock()
	for alias, entry := range view.rootFiles {
		if entry == file {
			delete(view.rootFiles, alias)
			return
		}
	}
}

func (file *RootFile) info(name string) diskfs.Info {
	return diskfs.Info{
		Name: name, Type: diskfs.TypeRegular | diskfs.TypeSeekable,
		Mode: 0444, Size: uint64(len(file.data)), Attributes: diskfs.AttributeReadOnly,
	}
}

func (file *RootFile) open(name string, flags diskfs.OpenFlags) (diskfs.Handle, error) {
	if flags&diskfs.OpenDirectory != 0 {
		return nil, fs.ErrInvalid
	}
	if flags&(diskfs.OpenWrite|diskfs.OpenCreate|diskfs.OpenExclusive|diskfs.OpenTruncate|diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0 {
		return nil, diskfs.ErrReadOnly
	}
	return &viewHandle{
		Handle: &rootFileHandle{file: file, name: name, data: *strings.NewReader(file.data)},
		name:   name,
	}, nil
}

func (*RootFile) Domain() diskfs.ObjectDomain { return diskfs.BuiltinFileObject }

func (file *RootFile) SameObject(other diskfs.ObjectIdentity) (bool, error) {
	entry, ok := other.(*RootFile)
	if !ok {
		return false, diskfs.ErrNotSupported
	}
	return file == entry, nil
}

type rootFileHandle struct {
	file   *RootFile
	name   string
	data   strings.Reader
	closed atomic.Bool
}

func (handle *rootFileHandle) ReadAt(buf []byte, offset int64) (int, error) {
	if handle.closed.Load() {
		return 0, fs.ErrClosed
	}
	return handle.data.ReadAt(buf, offset)
}

func (handle *rootFileHandle) Stat(context.Context) (diskfs.Info, error) {
	if handle.closed.Load() {
		return diskfs.Info{}, fs.ErrClosed
	}
	return handle.file.info(handle.name), nil
}

func (handle *rootFileHandle) Identity(context.Context) (diskfs.ObjectIdentity, error) {
	if handle.closed.Load() {
		return nil, fs.ErrClosed
	}
	return handle.file, nil
}

func (*rootFileHandle) WriteAt([]byte, int64) (int, error) { return 0, diskfs.ErrReadOnly }
func (*rootFileHandle) SetAttr(context.Context, diskfs.AttrUpdate) error {
	return diskfs.ErrReadOnly
}
func (*rootFileHandle) Truncate(context.Context, uint64) error { return diskfs.ErrReadOnly }
func (*rootFileHandle) Sync(context.Context) error             { return nil }
func (handle *rootFileHandle) Close() error {
	handle.closed.Store(true)
	return nil
}
