// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !darwin && !windows && (!linux || (!amd64 && !arm64))

package hostfs

import (
	"os"

	"go.one-one.info/emulation/diskfs"
)

func validateHostHandleTimes(update diskfs.AttrUpdate) error {
	if update.AccessTime != nil || update.ModTime != nil {
		return diskfs.ErrNotSupported
	}
	return nil
}

func setHostHandleTimes(_ *os.File, update diskfs.AttrUpdate) error {
	return validateHostHandleTimes(update)
}
