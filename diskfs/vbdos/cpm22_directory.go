// SPDX-License-Identifier: GPL-3.0-or-later

package vbdos

import (
	"encoding/binary"
	"errors"
	"io/fs"
)

const (
	cpmBlockSize       = 4096
	cpmBlocks          = 1024
	cpmDirectoryBlocks = 8 // blocks reserved for 1024 directory entries
	cpmExtentMask      = 1 // 4 KiB blocks, 16-bit block numbers, 32 KiB per entry
	cpmExtentSize      = 16384 * (cpmExtentMask + 1)
)

// CPM22DPB describes the same logical capacity as directoryRecords.
func CPM22DPB() [15]byte {
	return [15]byte{32, 0, 5, 31, cpmExtentMask, 0xff, 3, 0xff, 3, 0xff, 0, 0, 0, 0, 0}
}

type cpmDirEntry [32]byte

// directoryRecords gives Find and the allocation vector a consistent logical
// volume over the host files. The records are not accessible as raw sectors.
func (p *CPM22) directoryRecords(drive int) ([]cpmDirEntry, uint16, error) {
	var records []cpmDirEntry
	nextBlock := uint16(cpmDirectoryBlocks)
	for user := range p.areas {
		entries, err := p.files.ReadDir(p.ctx, drive, CPM22UserDirectory(byte(user)))
		if err != nil {
			if user != 0 && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, 0, err
		}
		for _, file := range entries {
			if file.Info.IsDir() {
				continue
			}
			name, err := p.gen.Parse(file.Name)
			if err != nil {
				continue
			}
			remaining := min(file.Info.Size, 128*65536)
			for extent := 0; ; extent += cpmExtentMask + 1 {
				if len(records) == cpmBlocks {
					return records, nextBlock, nil
				}
				var entry cpmDirEntry
				entry[0] = byte(user)
				copy(entry[1:12], name[:])
				cpmPutAttrs(entry[1:12], file.Info.Attributes)
				size := min(remaining, cpmExtentSize)
				count := int((size + 127) / 128)
				if count != 0 {
					last := extent + (count-1)/128
					entry[12], entry[14], entry[15] = byte(last&31), byte(last>>5), byte((count-1)%128+1)
				}
				blocks := (size + cpmBlockSize - 1) / cpmBlockSize
				for i := range int(min(blocks, uint64(cpmBlocks-nextBlock))) {
					binary.LittleEndian.PutUint16(entry[16+2*i:], nextBlock)
					nextBlock++
				}
				records = append(records, entry)
				remaining -= size
				if remaining == 0 {
					break
				}
			}
		}
	}
	return records, nextBlock, nil
}

func (p *CPM22) Allocation(drive byte, destination uint16) bool {
	_, blocks, err := p.directoryRecords(int(drive))
	if err != nil {
		return false
	}
	var alv [cpmBlocks / 8]byte
	for i := range blocks {
		alv[i/8] |= 0x80 >> (i % 8)
	}
	return p.guest.WriteBlock(destination, alv[:])
}

type cpmSearch struct {
	records []cpmDirEntry
	spec    [11]byte
	index   int
	drive   byte
	extent  byte
	high    byte
	user    byte
	all     bool
}

func cpmMatchName(spec, name []byte) bool {
	for i, b := range spec {
		b &= 0x7f
		if b != '?' && b != name[i]&0x7f {
			return false
		}
	}
	return true
}

func (p *CPM22) findFirst(fcb uint16, drive int, user byte, all bool) byte {
	guest := p.guest
	records, _, err := p.directoryRecords(drive)
	if err != nil {
		return 0xff
	}
	search := cpmSearch{records: records, drive: byte(drive), extent: guest.LoadByte(fcb + 12), high: guest.LoadByte(fcb + 14), user: user, all: all}
	for i := range search.spec {
		search.spec[i] = guest.LoadByte(fcb + 1 + uint16(i))
	}
	p.search = search
	return p.findNext(user)
}

func (p *CPM22) findNext(user byte) byte {
	search := &p.search
	dma := p.guest.DMA()
	if dma > 0xffff-(cpmRecordSize-1) || search.user != user {
		return 0xff
	}
	for search.index < len(search.records) {
		index := search.index
		search.index++
		entry := search.records[index]
		if !search.all && (entry[0] != user || !cpmMatchName(search.spec[:], entry[1:12]) ||
			search.extent != '?' && (entry[12]&^cpmExtentMask != search.extent&^cpmExtentMask || entry[14]&0x3f != search.high&0x3f)) {
			continue
		}
		var sector [cpmRecordSize]byte
		for slot := range 4 {
			i := index&^3 + slot
			if i < len(search.records) {
				copy(sector[32*slot:], search.records[i][:])
			} else {
				for j := 32 * slot; j < 32*(slot+1); j++ {
					sector[j] = 0xe5
				}
			}
		}
		if !p.guest.WriteBlock(dma, sector[:]) {
			break
		}
		return byte(index & 3)
	}
	p.search = cpmSearch{}
	return 0xff
}
