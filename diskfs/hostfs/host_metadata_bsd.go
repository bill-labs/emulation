// SPDX-License-Identifier: GPL-3.0-or-later

//go:build freebsd || netbsd

package hostfs

import (
	"io/fs"
	"os"
	"syscall"
	"time"

	"go.one-one.info/emulation/diskfs"
)

func bsdTime(value syscall.Timespec) time.Time {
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
	result.AccessTime = bsdTime(st.Atimespec)
	result.ChangeTime = bsdTime(st.Ctimespec)
}

func hostAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return bsdTime(st.Atimespec)
	}
	return info.ModTime()
}

func applyHostOpenFileMetadata(*os.File, *diskfs.Info) error { return nil }
func applyHostEntryIdentity(*os.Root, string, *diskfs.Info) error {
	return nil
}
