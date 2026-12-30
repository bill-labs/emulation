// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux || darwin

package hostfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"go.one-one.info/emulation/diskfs"
)

// RO is authoritative in the host mode. Only H/S/A live in this inode xattr;
// byte 0 is the format version, byte 1 the portable DOS mask (not host flags).
const hostDOSAttributeName = "user.microvfs.dosattrs"
const hostExtraAttributeMask = diskfs.AttributeHidden | diskfs.AttributeSystem | diskfs.AttributeArchive

func hostXattrUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS)
}

func readHostExtraAttributes(file *os.File) (diskfs.FileAttributes, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var data [3]byte // one excess byte detects oversized/corrupt values
	var count int
	var callErr error
	if err = raw.Control(func(fd uintptr) {
		count, callErr = unix.Fgetxattr(int(fd), hostDOSAttributeName, data[:])
	}); err != nil {
		return 0, err
	}
	if errors.Is(callErr, hostMissingXattr) || hostXattrUnsupported(callErr) {
		return 0, nil
	}
	if errors.Is(callErr, unix.ERANGE) {
		return 0, errors.Join(diskfs.ErrCorrupt, callErr)
	}
	if callErr != nil {
		return 0, callErr
	}
	if count != 2 || data[0] != 1 || diskfs.FileAttributes(data[1])&^hostExtraAttributeMask != 0 {
		return 0, diskfs.ErrCorrupt
	}
	return diskfs.FileAttributes(data[1]), nil
}

func setHostExtraAttributes(file *os.File, attributes diskfs.FileAttributes) error {
	want := attributes & hostExtraAttributeMask
	current, err := readHostExtraAttributes(file)
	if err != nil {
		// An explicit setter may repair a malformed private value.
		if !errors.Is(err, diskfs.ErrCorrupt) {
			return err
		}
	} else if current == want {
		return nil
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var callErr error
	if err = raw.Control(func(fd uintptr) {
		if want == 0 {
			callErr = unix.Fremovexattr(int(fd), hostDOSAttributeName)
		} else {
			callErr = unix.Fsetxattr(int(fd), hostDOSAttributeName, []byte{1, byte(want)}, 0)
		}
	}); err != nil {
		return err
	}
	if want == 0 && (errors.Is(callErr, hostMissingXattr) || hostXattrUnsupported(callErr)) {
		return nil
	}
	if hostXattrUnsupported(callErr) {
		return errors.Join(diskfs.ErrNotSupported, callErr)
	}
	return callErr
}

const hostMetadataOpenFlags = unix.O_NONBLOCK

func applyHostOpenFileMetadata(file *os.File, result *diskfs.Info) error {
	if result.Type&(diskfs.TypeRegular|diskfs.TypeDirectory) == 0 {
		return nil
	}
	attributes, err := readHostExtraAttributes(file)
	if err == nil {
		result.Attributes |= attributes
	}
	return err
}

func applyHostEntryIdentity(root *os.Root, name string, result *diskfs.Info) error {
	if result.Type&(diskfs.TypeRegular|diskfs.TypeDirectory) == 0 {
		return nil // final symlinks and special nodes are never opened for xattrs
	}
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil {
		opened := infoFromOS(info)
		if opened.Device != result.Device || opened.Inode != result.Inode {
			err = diskfs.ErrBusy
		} else {
			err = applyHostOpenFileMetadata(file, result)
		}
	}
	return errors.Join(err, file.Close())
}
