// SPDX-License-Identifier: GPL-3.0-or-later

package diskpart

import (
	"cmp"
	"encoding/binary"
	"io"
	"slices"

	"go.one-one.info/emulation/diskfs"
)

// MBREntry describes a partition in 512-byte sectors. For a logical
// partition, the sector immediately before Start is reserved for its EBR.
type MBREntry struct {
	Number   uint32
	Start    uint32
	Sectors  uint32
	Type     byte
	Bootable bool
}

func entryCHS(lba uint32) [3]byte {
	const heads, sectors = 255, 63
	cylinder := lba / (heads * sectors)
	if cylinder > 1023 {
		return [3]byte{254, 255, 255}
	}
	head := (lba / sectors) % heads
	sector := lba%sectors + 1
	return [3]byte{byte(head), byte(sector) | byte(cylinder>>2)&0xc0, byte(cylinder)}
}

func encodeMBREntry(record []byte, entry MBREntry, relativeTo uint32) {
	if entry.Bootable {
		record[0] = 0x80
	}
	start, end := entryCHS(entry.Start), entryCHS(entry.Start+entry.Sectors-1)
	copy(record[1:4], start[:])
	record[4] = entry.Type
	copy(record[5:8], end[:])
	binary.LittleEndian.PutUint32(record[8:12], entry.Start-relativeTo)
	binary.LittleEndian.PutUint32(record[12:16], entry.Sectors)
}

func writeTableSector(target io.WriterAt, lba uint32, sector *[mbrSize]byte) error {
	sector[510], sector[511] = 0x55, 0xaa
	n, err := target.WriteAt(sector[:], int64(lba)*mbrSize)
	if err == nil && n != len(sector) {
		return io.ErrShortWrite
	}
	return err
}

// WriteMBR replaces the partition entries in sector zero and writes any EBRs.
// A logical chain occupies the primary slot immediately after the final primary
// entry. The caller owns an unpublished image or an exclusive staged copy.
func WriteMBR(target io.WriterAt, boot [mbrSize]byte, diskSectors uint32, entries []MBREntry) error {
	if diskSectors < 2 || len(entries) > partMaxCount {
		return diskfs.ErrInvalidArgument
	}
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b MBREntry) int { return cmp.Compare(a.Number, b.Number) })
	var primaryEnd uint32
	var logical []MBREntry
	var extents []extent
	var blankEntry [mbrPartSize]byte
	for index, entry := range entries {
		if entry.Number == 0 || entry.Start == 0 || entry.Start >= diskSectors || entry.Sectors == 0 ||
			entry.Sectors > diskSectors-entry.Start || entry.Type == 0 || entry.Type == 0xee ||
			mbrExtended(entry.Type) || index > 0 && entry.Number == entries[index-1].Number {
			return diskfs.ErrInvalidArgument
		}
		start := entry.Start
		if entry.Number <= mbrPartCount {
			primaryEnd = entry.Number
		} else {
			if entry.Number != uint32(5+len(logical)) || start < 2 {
				return diskfs.ErrInvalidArgument
			}
			start--
			logical = append(logical, entry)
		}
		if err := addExtent(&extents, uint64(start), uint64(entry.Start+entry.Sectors-1), entry.Number, blankEntry[:], 0); err != nil {
			return err
		}
	}
	if len(logical) > 0 {
		if primaryEnd >= mbrPartCount {
			return diskfs.ErrInvalidArgument
		}
		base := logical[0].Start - 1
		last := logical[len(logical)-1]
		end := last.Start + last.Sectors
		for index, entry := range entries {
			if entry.Number <= mbrPartCount && rangesOverlap(uint64(base), uint64(end-1), uint64(entry.Start), uint64(entry.Start+entry.Sectors-1)) {
				return diskfs.ErrInvalidArgument
			}
			if entry.Number > 5 && entry.Start <= entries[index-1].Start {
				return diskfs.ErrInvalidArgument
			}
		}
		for index, entry := range logical {
			lba := entry.Start - 1
			var ebr [mbrSize]byte
			encodeMBREntry(ebr[mbrPartOffset:], entry, lba)
			if index+1 < len(logical) {
				next := logical[index+1].Start - 1
				encodeMBREntry(ebr[mbrPartOffset+mbrPartSize:], MBREntry{Start: next, Sectors: end - next, Type: 0x0f}, base)
			}
			if err := writeTableSector(target, lba, &ebr); err != nil {
				return err
			}
		}
		clear(boot[mbrPartOffset:510])
		encodeMBREntry(boot[mbrPartOffset+int(primaryEnd)*mbrPartSize:], MBREntry{Start: base, Sectors: end - base, Type: 0x0f}, 0)
	} else {
		clear(boot[mbrPartOffset:510])
	}
	for _, entry := range entries {
		if entry.Number <= mbrPartCount {
			encodeMBREntry(boot[mbrPartOffset+int(entry.Number-1)*mbrPartSize:], entry, 0)
		}
	}
	return writeTableSector(target, 0, &boot)
}
