package fatfs

// SPDX-License-Identifier: GPL-3.0-or-later

import "go.one-one.info/emulation/diskfs"

// The FAT ID identifies a BPB-free floppy together with its exact size.
// MSX Technical Data Book, "MS-DOS Disk formats", and DOS 1.x geometry.
var floppyFormats = [...]struct {
	sectors, cluster, root, fat uint32
}{
	{720, 2, 112, 2},  // 0xf8
	{1440, 2, 112, 3}, // 0xf9
	{640, 2, 112, 1},  // 0xfa
	{1280, 2, 112, 2}, // 0xfb
	{360, 1, 64, 2},   // 0xfc
	{720, 2, 112, 2},  // 0xfd
	{320, 1, 64, 1},   // 0xfe
	{640, 2, 112, 1},  // 0xff
}

func probeBPBFreeFloppy(backing diskfs.Handle, size uint64) (*Volume, error) {
	const sectorSize = 512
	if size < 160<<10 || size > 720<<10 || size%sectorSize != 0 {
		return nil, diskfs.ErrNotSupported
	}
	var header [3]byte
	if err := readFullAt(backing, header[:], sectorSize); err != nil {
		return nil, err
	}
	media := header[0]
	if media < 0xf8 {
		return nil, diskfs.ErrNotSupported
	}
	format := floppyFormats[media-0xf8]
	if uint64(format.sectors)*sectorSize != size {
		return nil, diskfs.ErrNotSupported
	}
	root := 1 + 2*format.fat
	data := root + format.root*32/sectorSize
	volume := &Volume{sectorSize: sectorSize, clusterSectors: format.cluster,
		clusterSize: uint64(format.cluster) * sectorSize, reserved: 1,
		fatCopies: 2, mirrorFAT: true, fatSectors: format.fat, totalSectors: format.sectors,
		rootEntries: format.root, rootBase: root, dataStart: data,
		maxCluster: (format.sectors-data)/format.cluster + 2, kind: fat12, media: media, legacyDirectory: true}
	if err := checkFloppyFAT(backing, volume); err != nil {
		return nil, err
	}
	return volume, nil
}

func checkFloppyFAT(backing diskfs.Handle, v *Volume) error {
	for index := range v.fatCopies {
		offset := int64(v.reserved+index*v.fatSectors) * int64(v.sectorSize)
		var header [3]byte
		if err := readFullAt(backing, header[:], offset); err != nil {
			return err
		}
		if header[0] != v.media || header[1]&0x8f != 0x8f || header[2] != 0xff {
			return diskfs.ErrNotSupported
		}
	}
	return nil
}
