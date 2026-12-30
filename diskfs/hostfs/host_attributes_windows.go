// SPDX-License-Identifier: GPL-3.0-or-later

package hostfs

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"go.one-one.info/emulation/diskfs"
)

const hostMetadataOpenFlags = 0

var reopenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// Reopen the retained object with metadata access even if the data handle was
// opened for reading. Looking up its original path could select a different file.
func withHostMetadataHandle(file *os.File, use func(windows.Handle) error) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var openErr error
	var handle windows.Handle
	if err := raw.Control(func(fd uintptr) {
		reopened, _, callErr := reopenFile.Call(fd, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_FLAG_BACKUP_SEMANTICS)
		handle = windows.Handle(reopened)
		if handle == windows.InvalidHandle {
			openErr = callErr
		}
	}); err != nil {
		return err
	}
	if openErr != nil {
		return openErr
	}
	return errors.Join(use(handle), windows.CloseHandle(handle))
}

func setHostModeAndAttributes(file *os.File, update diskfs.AttrUpdate) error {
	if update.Attributes == nil && update.Mode == nil {
		return nil
	}
	return withHostMetadataHandle(file, func(handle windows.Handle) error {
		var current windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(handle, &current); err != nil {
			return err
		}
		// The DOS attribute bits have the same values in FILE_ATTRIBUTE_*.
		attributes := current.FileAttributes &^ windows.FILE_ATTRIBUTE_NORMAL
		if update.Attributes != nil {
			attributes = attributes&^uint32(diskfs.AttributeMask) | uint32(*update.Attributes)
		} else if update.Mode.Perm()&0o200 == 0 {
			attributes |= windows.FILE_ATTRIBUTE_READONLY
		} else {
			attributes &^= windows.FILE_ATTRIBUTE_READONLY
		}
		if attributes == 0 {
			attributes = windows.FILE_ATTRIBUTE_NORMAL
		}
		if attributes == current.FileAttributes {
			return nil
		}
		basic := struct {
			times      [4]int64
			attributes uint32
			padding    uint32
		}{attributes: attributes}
		return windows.SetFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)))
	})
}

func validateHostHandleTimes(diskfs.AttrUpdate) error { return nil }

func setHostHandleTimes(file *os.File, update diskfs.AttrUpdate) error {
	if update.AccessTime == nil && update.ModTime == nil {
		return nil
	}
	var access, modified *windows.Filetime
	if update.AccessTime != nil {
		value := windows.NsecToFiletime(update.AccessTime.UnixNano())
		access = &value
	}
	if update.ModTime != nil {
		value := windows.NsecToFiletime(update.ModTime.UnixNano())
		modified = &value
	}
	return withHostMetadataHandle(file, func(handle windows.Handle) error {
		return windows.SetFileTime(handle, nil, access, modified)
	})
}
