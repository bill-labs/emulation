// Package diskpart validates primary and logical partition extents in MBR disk images.
package diskpart

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"encoding/binary"
	"errors"
	"io"

	"go.one-one.info/emulation/diskfs"
	sn "go.one-one.info/sn-go"
)

// Internal parser geometry and resource bounds.
const (
	mbrSize       = 512
	mbrPartOffset = 446
	mbrPartSize   = 16
	mbrPartCount  = 4
	partMaxCount  = 1024
)

// Partition is a validated byte extent in a disk image.
type Partition struct {
	Offset      uint64
	Size        uint64
	Number      uint32
	Type        byte
	Bootable    bool
	EntryOffset uint64 // byte offset of the partition record in the image
}

type extent struct {
	Partition
	end uint64
}

type scanner struct {
	reader io.ReaderAt
	size   uint64
}

func readFullAt(reader io.ReaderAt, buffer []byte, offset int64) error {
	n, err := reader.ReadAt(buffer, offset)
	if n == len(buffer) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (s scanner) readAt(offset uint64, buffer []byte) error {
	if offset > s.size || uint64(len(buffer)) > s.size-offset || offset > sn.MaxInt64 {
		return diskfs.ErrCorrupt
	}
	return readFullAt(s.reader, buffer, int64(offset))
}

func zero(buffer []byte) bool {
	for _, value := range buffer {
		if value != 0 {
			return false
		}
	}
	return true
}

func add(first, second uint64) (uint64, bool) {
	if second > sn.MaxUint64-first {
		return 0, false
	}
	return first + second, true
}

func multiply(first, second uint64) (uint64, bool) {
	if first != 0 && second > sn.MaxUint64/first {
		return 0, false
	}
	return first * second, true
}

func rangesOverlap(firstStart, firstEnd, secondStart, secondEnd uint64) bool {
	return firstStart <= secondEnd && secondStart <= firstEnd
}

func lbaExtent(startLBA, sectors, blockSize, deviceSize uint64) (uint64, uint64, error) {
	if startLBA == 0 || sectors == 0 {
		return 0, 0, diskfs.ErrCorrupt
	}
	start, ok := multiply(startLBA, blockSize)
	if !ok {
		return 0, 0, diskfs.ErrCorrupt
	}
	size, ok := multiply(sectors, blockSize)
	if !ok || size == 0 {
		return 0, 0, diskfs.ErrCorrupt
	}
	end, ok := add(start, size-1)
	if !ok || end >= deviceSize || end > sn.MaxInt64 {
		return 0, 0, diskfs.ErrCorrupt
	}
	return start, end, nil
}

func addExtent(parts *[]extent, start, end uint64, number uint32, entry []byte, entryOffset uint64) error {
	if len(*parts) >= partMaxCount {
		return diskfs.ErrNotSupported
	}
	for _, part := range *parts {
		if rangesOverlap(start, end, part.Offset, part.end) {
			return diskfs.ErrCorrupt
		}
	}
	item := extent{
		Partition: Partition{Offset: start, Size: end - start + 1, Number: number, Type: entry[4], Bootable: entry[0] == 0x80, EntryOffset: entryOffset},
		end:       end,
	}
	*parts = append(*parts, item)
	return nil
}

func mbrEntryEmpty(entry []byte) bool { return zero(entry[:mbrPartSize]) }

func mbrExtended(partType byte) bool {
	return partType == 0x05 || partType == 0x0f || partType == 0x85
}

func (s scanner) scanEBR(baseLBA, containerSectors uint64, parts *[]extent) error {
	containerEnd, ok := add(baseLBA, containerSectors-1)
	if !ok {
		return diskfs.ErrCorrupt
	}
	seen := make([]uint64, 0, partMaxCount)
	relativeLBA := uint64(0)
	logicalNumber := uint32(5)
	for {
		currentLBA, ok := add(baseLBA, relativeLBA)
		if !ok || currentLBA > containerEnd || len(seen) >= partMaxCount {
			return diskfs.ErrCorrupt
		}
		for _, previous := range seen {
			if previous == currentLBA {
				return diskfs.ErrCorrupt
			}
		}
		ebrByte, ok := multiply(currentLBA, mbrSize)
		if !ok {
			return diskfs.ErrCorrupt
		}
		for _, part := range *parts {
			if ebrByte >= part.Offset && ebrByte <= part.end {
				return diskfs.ErrCorrupt
			}
		}
		seen = append(seen, currentLBA)
		sector := make([]byte, mbrSize)
		if err := s.readAt(ebrByte, sector); err != nil {
			return err
		}
		if sector[510] != 0x55 || sector[511] != 0xaa ||
			!mbrEntryEmpty(sector[mbrPartOffset+2*mbrPartSize:]) ||
			!mbrEntryEmpty(sector[mbrPartOffset+3*mbrPartSize:]) {
			return diskfs.ErrCorrupt
		}

		entry := sector[mbrPartOffset : mbrPartOffset+mbrPartSize]
		partType := entry[4]
		relativeStart := uint64(binary.LittleEndian.Uint32(entry[8:12]))
		sectors := uint64(binary.LittleEndian.Uint32(entry[12:16]))
		if (entry[0] != 0 && entry[0] != 0x80) || partType == 0 ||
			(mbrExtended(partType) || partType == 0xee) || relativeStart == 0 || sectors == 0 {
			return diskfs.ErrCorrupt
		}
		startLBA, ok := add(currentLBA, relativeStart)
		if !ok || startLBA < baseLBA || startLBA > containerEnd {
			return diskfs.ErrCorrupt
		}
		start, end, err := lbaExtent(startLBA, sectors, mbrSize, s.size)
		if err != nil {
			return err
		}
		for _, location := range seen {
			locationByte, ok := multiply(location, mbrSize)
			if !ok || (locationByte >= start && locationByte <= end) {
				return diskfs.ErrCorrupt
			}
		}
		if end/mbrSize > containerEnd {
			return diskfs.ErrCorrupt
		}
		if err := addExtent(parts, start, end, logicalNumber, entry, ebrByte+mbrPartOffset); err != nil {
			return err
		}
		logicalNumber++

		link := sector[mbrPartOffset+mbrPartSize : mbrPartOffset+2*mbrPartSize]
		if mbrEntryEmpty(link) {
			return nil
		}
		relativeLBA = uint64(binary.LittleEndian.Uint32(link[8:12]))
		linkSectors := uint64(binary.LittleEndian.Uint32(link[12:16]))
		if link[0] != 0 || !mbrExtended(link[4]) || relativeLBA == 0 || linkSectors == 0 ||
			relativeLBA > containerSectors || linkSectors > containerSectors-relativeLBA {
			return diskfs.ErrCorrupt
		}
	}
}

func (s scanner) scanMBR(mbr []byte) ([]extent, error) {
	parts := make([]extent, 0, mbrPartCount)
	var starts, ends [mbrPartCount]uint64
	var occupied [mbrPartCount]bool
	var extendedLBA, extendedSectors uint64
	extendedCount := 0
	for index := 0; index < mbrPartCount; index++ {
		entry := mbr[mbrPartOffset+index*mbrPartSize : mbrPartOffset+(index+1)*mbrPartSize]
		if mbrEntryEmpty(entry) {
			continue
		}
		if entry[0] != 0 && entry[0] != 0x80 {
			return nil, diskfs.ErrCorrupt
		}
		partType := entry[4]
		startLBA := uint64(binary.LittleEndian.Uint32(entry[8:12]))
		sectors := uint64(binary.LittleEndian.Uint32(entry[12:16]))
		if partType == 0 || startLBA == 0 || sectors == 0 {
			return nil, diskfs.ErrCorrupt
		}
		start, end, err := lbaExtent(startLBA, sectors, mbrSize, s.size)
		if err != nil {
			return nil, err
		}
		for previous := 0; previous < index; previous++ {
			if occupied[previous] && rangesOverlap(start, end, starts[previous], ends[previous]) {
				return nil, diskfs.ErrCorrupt
			}
		}
		occupied[index], starts[index], ends[index] = true, start, end
		if mbrExtended(partType) {
			extendedCount++
			if extendedCount > 1 {
				return nil, diskfs.ErrCorrupt
			}
			extendedLBA, extendedSectors = startLBA, sectors
			continue
		}
		if err := addExtent(&parts, start, end, uint32(index+1), entry, uint64(mbrPartOffset+index*mbrPartSize)); err != nil {
			return nil, err
		}
	}
	if len(parts) == 0 && extendedCount == 0 {
		return nil, diskfs.ErrNotSupported
	}
	if extendedCount != 0 {
		if err := s.scanEBR(extendedLBA, extendedSectors, &parts); err != nil {
			return nil, err
		}
	}
	if len(parts) == 0 {
		return nil, diskfs.ErrCorrupt
	}
	return parts, nil
}

// Scan validates a partition table and returns its active partitions in table
// order. A missing signature or a valid empty table returns ErrNotSupported.
func Scan(reader io.ReaderAt, deviceSize uint64) ([]Partition, error) {
	if reader == nil {
		return nil, diskfs.ErrInvalidArgument
	}
	if deviceSize < mbrSize || deviceSize > sn.MaxInt64 {
		return nil, diskfs.ErrNotSupported
	}
	s := scanner{reader: reader, size: deviceSize}
	mbr := make([]byte, mbrSize)
	if err := s.readAt(0, mbr); err != nil {
		return nil, err
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa {
		return nil, diskfs.ErrNotSupported
	}
	for index := 0; index < mbrPartCount; index++ {
		if mbr[mbrPartOffset+index*mbrPartSize+4] == 0xee {
			return nil, diskfs.ErrNotSupported
		}
	}
	parts, err := s.scanMBR(mbr)
	if err != nil {
		return nil, err
	}
	result := make([]Partition, len(parts))
	for index := range parts {
		result[index] = parts[index].Partition
	}
	return result, nil
}
