// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !darwin && !linux && !windows && !freebsd && !netbsd && !openbsd && !dragonfly && !solaris && !illumos

package hostfs

import (
	"io/fs"
	"os"
	"time"

	"go.one-one.info/emulation/diskfs"
)

func applyHostMetadata(fs.FileInfo, *diskfs.Info) {}

func hostAccessTime(info fs.FileInfo) time.Time { return info.ModTime() }

func applyHostOpenFileMetadata(*os.File, *diskfs.Info) error { return nil }
func applyHostEntryIdentity(*os.Root, string, *diskfs.Info) error {
	return nil
}
