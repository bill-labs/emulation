// SPDX-License-Identifier: GPL-3.0-or-later

package imagefs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/diskpart"
	"go.one-one.info/emulation/diskfs/fatfs"
)

// PartitionInfo is a partition identified by the number used by OpenPartition.
// Number 0 denotes an image containing a FAT volume without a partition table.
type PartitionInfo struct {
	Number uint32
	Size   uint64
	Err    error // a failure to open this partition as a FAT volume
}

// InspectPartitions reads the partition table once and checks each volume
// read-only, without registering mounts or changing the image's write owner.
func (i *Image) InspectPartitions(ctx context.Context, codepage uint32) ([]PartitionInfo, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	probe := func(backing section) error {
		volume, err := (&fatfs.Driver{}).Mount(ctx, backing, codepage, true)
		if err == nil {
			volume.Discard()
		}
		return err
	}
	whole := section{image: i, length: i.size}
	parts, err := diskpart.Scan(whole, uint64(i.size))
	if err != nil {
		// A FAT boot sector can also end in 55 AA. Its boot code can
		// occupy the same bytes as the entries of an MBR.
		if !errors.Is(err, diskfs.ErrNotSupported) && !errors.Is(err, diskfs.ErrCorrupt) {
			return nil, err
		}
		if volumeErr := probe(whole); volumeErr == nil {
			return []PartitionInfo{{Size: uint64(i.size)}}, nil
		} else if errors.Is(err, diskfs.ErrNotSupported) {
			return nil, fmt.Errorf("no readable FAT volume: %w", volumeErr)
		}
		return nil, fmt.Errorf("partition table: %w", err)
	}

	result := make([]PartitionInfo, 0, len(parts))
	for _, p := range parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result = append(result, PartitionInfo{
			Number: p.Number, Size: p.Size, Err: probe(section{i, int64(p.Offset), int64(p.Size)}),
		})
	}
	return result, nil
}
