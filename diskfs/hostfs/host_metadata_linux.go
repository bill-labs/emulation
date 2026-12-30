// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package hostfs

import (
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"go.one-one.info/emulation/diskfs"
)

func linuxTime(value syscall.Timespec) time.Time {
	return time.Unix(int64(value.Sec), int64(value.Nsec))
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
	result.AccessTime = linuxTime(st.Atim)
	result.ChangeTime = linuxTime(st.Ctim)
}

func hostAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return linuxTime(st.Atim)
	}
	return info.ModTime()
}

const hostMissingXattr = unix.ENODATA
