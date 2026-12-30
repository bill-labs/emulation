// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package hostfs

import (
	"io/fs"
	"os"
	"syscall"
	"time"

	"go.one-one.info/emulation/diskfs"
)

func windowsTime(value syscall.Filetime) time.Time {
	return time.Unix(0, value.Nanoseconds())
}

func applyHostMetadata(info fs.FileInfo, result *diskfs.Info) {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return
	}
	result.CreateTime = windowsTime(st.CreationTime)
	result.AccessTime = windowsTime(st.LastAccessTime)
	result.Attributes = diskfs.FileAttributes(st.FileAttributes) & diskfs.AttributeMask
}

func hostAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return windowsTime(st.LastAccessTime)
	}
	return info.ModTime()
}

func applyHostOpenFileMetadata(file *os.File, result *diskfs.Info) error {
	var data syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &data); err != nil {
		return err
	}
	result.Device = uint64(data.VolumeSerialNumber)
	result.Inode = uint64(data.FileIndexHigh)<<32 | uint64(data.FileIndexLow)
	result.Attributes = diskfs.FileAttributes(data.FileAttributes) & diskfs.AttributeMask
	return nil
}

func applyHostEntryIdentity(root *os.Root, name string, result *diskfs.Info) error {
	if result.Type&(diskfs.TypeRegular|diskfs.TypeDirectory) == 0 {
		return nil
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	err = applyHostOpenFileMetadata(file, result)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
