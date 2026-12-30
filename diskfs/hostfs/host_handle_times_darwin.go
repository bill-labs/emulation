// SPDX-License-Identifier: GPL-3.0-or-later

package hostfs

import (
	"os"
	"time"

	"golang.org/x/sys/unix"

	"go.one-one.info/emulation/diskfs"
)

func validateHostHandleTimes(diskfs.AttrUpdate) error { return nil }

func setHostHandleTimes(file *os.File, update diskfs.AttrUpdate) error {
	if update.AccessTime == nil && update.ModTime == nil {
		return nil
	}
	var access, modified time.Time
	if update.AccessTime == nil || update.ModTime == nil {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		access, modified = hostAccessTime(info), info.ModTime()
	}
	if update.AccessTime != nil {
		access = *update.AccessTime
	}
	if update.ModTime != nil {
		modified = *update.ModTime
	}
	times := [2]unix.Timeval{
		unix.NsecToTimeval(access.Truncate(time.Microsecond).UnixNano()),
		unix.NsecToTimeval(modified.Truncate(time.Microsecond).UnixNano()),
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var callErr error
	if err := raw.Control(func(fd uintptr) {
		callErr = unix.Futimes(int(fd), times[:])
	}); err != nil {
		return err
	}
	return callErr
}
