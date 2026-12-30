// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !windows

package hostfs

import (
	"errors"
	"io/fs"
	"os"

	"go.one-one.info/emulation/diskfs"
)

func setHostModeAndAttributes(file *os.File, update diskfs.AttrUpdate) error {
	if update.Mode == nil && update.Attributes == nil {
		return nil
	}
	info, err := file.Stat()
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
	// Clearing RO must allow a simultaneous H/S/A update on Linux, where
	// user xattrs require write permission. Restore the original mode if
	// the xattr update fails; all operations address this retained file.
	earlyMode := update.Attributes != nil && *update.Attributes&diskfs.AttributeReadOnly == 0 && info.Mode().Perm()&0o222 == 0
	if earlyMode {
		if err := file.Chmod(mode); err != nil {
			return err
		}
	}
	if update.Attributes != nil {
		if err := setHostExtraAttributes(file, *update.Attributes); err != nil {
			if earlyMode {
				return errors.Join(err, file.Chmod(info.Mode()))
			}
			return err
		}
	}
	return file.Chmod(mode)
}
