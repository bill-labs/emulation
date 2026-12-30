// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64)

package hostfs

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"go.one-one.info/emulation/diskfs"
)

func validateHostHandleTimes(diskfs.AttrUpdate) error { return nil }

func setHostHandleTimes(file *os.File, update diskfs.AttrUpdate) error {
	if update.AccessTime == nil && update.ModTime == nil {
		return nil
	}
	// Linux futimens is utimensat(fd, NULL, times, 0). Keep nanoseconds
	// and object identity; Futimes would discard sub-microsecond precision.
	// https://man7.org/linux/man-pages/man2/utimensat.2.html
	const omit = (1 << 30) - 2
	times := [2]syscall.Timespec{{Nsec: omit}, {Nsec: omit}}
	if update.AccessTime != nil {
		times[0] = syscall.Timespec{Sec: update.AccessTime.Unix(), Nsec: int64(update.AccessTime.Nanosecond())}
	}
	if update.ModTime != nil {
		times[1] = syscall.Timespec{Sec: update.ModTime.Unix(), Nsec: int64(update.ModTime.Nanosecond())}
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var callErr syscall.Errno
	err = raw.Control(func(fd uintptr) {
		_, _, callErr = syscall.Syscall6(syscall.SYS_UTIMENSAT, fd, 0, uintptr(unsafe.Pointer(&times[0])), 0, 0, 0)
	})
	runtime.KeepAlive(&times)
	if err != nil {
		return err
	}
	if callErr != 0 {
		return callErr
	}
	return nil
}
