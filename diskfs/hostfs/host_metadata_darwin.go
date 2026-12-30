// SPDX-License-Identifier: GPL-3.0-or-later

//go:build darwin

package hostfs

import (
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"go.one-one.info/emulation/diskfs"
)

func darwinTime(value syscall.Timespec) time.Time {
	return time.Unix(value.Sec, value.Nsec)
}

func applyHostMetadata(info fs.FileInfo, result *diskfs.Info) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	result.UID = st.Uid
	result.GID = st.Gid
	result.Inode = st.Ino
	result.Device = uint64(st.Dev)
	result.AccessTime = darwinTime(st.Atimespec)
	result.ChangeTime = darwinTime(st.Ctimespec)
}

func hostAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return darwinTime(st.Atimespec)
	}
	return info.ModTime()
}

const hostMissingXattr = unix.ENOATTR
