package diskfs

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"errors"
	"io/fs"
)

// Errors used by directory-backed disk adapters.
var (
	ErrInvalidArgument       = errors.New("disk: invalid argument")
	ErrInvalidName           = errors.New("disk: invalid file name")
	ErrInvalidPath           = errors.New("disk: invalid path")
	ErrNotExist        error = entryError{message: "disk: file not found", standard: fs.ErrNotExist}
	ErrExist           error = entryError{message: "disk: file already exists", standard: fs.ErrExist}
	ErrBusy                  = errors.New("disk: device busy")
	ErrNotEmpty              = errors.New("disk: directory not empty")
	ErrReadOnly              = errors.New("disk: read-only filesystem")
	ErrWriteProtected  error = entryError{message: ErrReadOnly.Error(), standard: ErrReadOnly}
	ErrDirectoryFull         = errors.New("disk: directory full")
	ErrNoSpace               = errors.New("disk: no space left on device")
	ErrCrossDevice           = errors.New("disk: cross-device operation")
	ErrNotSupported          = errors.New("disk: operation not supported")
	ErrNoMedium              = errors.New("disk: no medium")
	ErrMediaChanged          = errors.New("disk: medium contents have changed")
	ErrCorrupt               = errors.New("disk: filesystem corrupted")
	ErrFileAllocation  error = entryError{message: "disk: invalid file cluster chain", standard: ErrCorrupt}
)

type entryError struct {
	message  string
	standard error
}

func (e entryError) Error() string        { return e.message }
func (e entryError) Is(target error) bool { return target == e.standard }
