// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux && !darwin && !windows

package hostfs

import (
	"context"
	"os"

	"go.one-one.info/emulation/diskfs"
)

func validateHostAttributes(attributes *diskfs.FileAttributes) error {
	if attributes != nil && *attributes&^diskfs.AttributeReadOnly != 0 {
		return diskfs.ErrNotSupported
	}
	return nil
}

func setHostExtraAttributes(*os.File, diskfs.FileAttributes) error { return nil }

func setHostPathAttributes(context.Context, *os.Root, string, diskfs.AttrUpdate) (bool, error) {
	return false, nil
}
