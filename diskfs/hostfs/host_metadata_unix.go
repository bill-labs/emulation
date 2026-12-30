// SPDX-License-Identifier: GPL-3.0-or-later

//go:build openbsd || dragonfly || solaris || illumos

package hostfs

import (
	"io/fs"
	"os"
	"syscall"
	"time"

	"go.one-one.info/emulation/diskfs"
)

func unixTime(value syscall.Timespec) time.Time {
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
	result.AccessTime = unixTime(st.Atim)
	result.ChangeTime = unixTime(st.Ctim)
}

func hostAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return unixTime(st.Atim)
	}
	return info.ModTime()
}

func applyHostOpenFileMetadata(*os.File, *diskfs.Info) error { return nil }
func applyHostEntryIdentity(*os.Root, string, *diskfs.Info) error {
	return nil
}
