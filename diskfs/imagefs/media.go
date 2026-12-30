// SPDX-License-Identifier: GPL-3.0-or-later

package imagefs

import (
	"context"
	"fmt"
	"io/fs"
	"os"

	"go.one-one.info/emulation/diskfs"
)

// ReplaceMedium changes the medium beneath all directory and sector views.
// The caller passes a locked file, or nil to eject. The image takes ownership
// only when changed is true. An error from closing the old file can accompany
// a successful change. Open file handles keep their original generation.
func (i *Image) ReplaceMedium(ctx context.Context, file *os.File, size int64, readOnly bool) (changed bool, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if i.closed {
		return false, fs.ErrClosed
	}
	if file == i.file {
		if file == nil {
			return false, nil
		}
		return false, diskfs.ErrInvalidArgument
	}
	if file != nil {
		// Mount read-only for validation. Each mounted partition must be
		// accessible before the old medium is touched.
		candidate, err := New(file, size, true)
		if err != nil {
			return false, err
		}
		for number, directory := range i.partitions {
			if _, err := candidate.openPartition(ctx, number, directory.codepage, directory.allowSectorOnly); err != nil {
				return false, fmt.Errorf("partition %d: %w", number, err)
			}
		}
	} else {
		size, readOnly = 0, true
	}
	if i.file != nil && !i.readOnly && !i.rawWriter {
		if err := i.suspendVolumesLocked(ctx); err != nil {
			return false, err
		}
	}
	if err := i.syncLocked(); err != nil {
		return false, err
	}
	for _, directory := range i.partitions {
		if directory.volume != nil {
			directory.volume.Discard()
			directory.volume = nil
		}
	}
	old := i.file
	i.file, i.size, i.readOnly = file, size, readOnly
	i.rawWriter, i.rawPhase = false, false
	i.generation = i.nextRevisionLocked()
	i.table = nil
	clear(i.cache[:])
	if old != nil {
		return true, old.Close()
	}
	return true, nil
}
