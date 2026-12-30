// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux || darwin || windows

package hostfs

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"go.one-one.info/emulation/diskfs"
)

func validateHostAttributes(attributes *diskfs.FileAttributes) error {
	if attributes != nil && *attributes&^diskfs.AttributeMask != 0 {
		return diskfs.ErrNotSupported
	}
	return nil
}

// Attribute updates select one confined opened object for all fields. A rename
// after Open cannot send mode/time/size updates to a replacement of its name.
// Non-attribute updates retain the existing path API on other code paths.
func setHostPathAttributes(ctx context.Context, root *os.Root, name string, update diskfs.AttrUpdate) (bool, error) {
	if update.Attributes == nil {
		return false, nil
	}
	if ctx == nil {
		return true, diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if err := validateHostAttributes(update.Attributes); err != nil {
		return true, err
	}
	if update.CreateTime != nil {
		return true, diskfs.ErrNotSupported
	}
	if err := validateHostHandleTimes(update); err != nil {
		return true, err
	}
	if update.Size != nil && *update.Size > uint64(^uint64(0)>>1) {
		return true, diskfs.ErrInvalidArgument
	}
	info, err := root.Stat(name)
	if err != nil {
		return true, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return true, diskfs.ErrNotSupported
	}
	flags := os.O_RDONLY | hostMetadataOpenFlags
	if update.Size != nil {
		flags = os.O_WRONLY | hostMetadataOpenFlags
	}
	file, err := root.OpenFile(name, flags, 0)
	if err != nil {
		return true, err
	}
	opened, err := file.Stat()
	if err == nil && !os.SameFile(info, opened) {
		err = diskfs.ErrBusy
	}
	if err == nil && update.Size != nil && opened.IsDir() {
		err = fs.ErrInvalid
	}
	if err == nil {
		err = (&hostHandle{file: file}).SetAttr(ctx, update)
	}
	return true, errors.Join(err, file.Close())
}
