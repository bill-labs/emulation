// SPDX-License-Identifier: GPL-3.0-or-later

// FAT formatting algorithms from MicroVFS, revision c8c1ad76ba2f.
package fatfs

import (
	"context"
	"encoding/binary"
	"io"
	"io/fs"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.one-one.info/emulation/diskfs"
	sn "go.one-one.info/sn-go"
)

// FormatType selects automatic, FAT12, FAT16, or FAT32 geometry.
type FormatType uint32

// Supported explicit and automatic FAT format types.
const (
	FormatAuto  FormatType = 0
	FormatFAT12 FormatType = 12
	FormatFAT16 FormatType = 16
	FormatFAT32 FormatType = 32
)

// FormatFlags select optional formatter behaviour.
type FormatFlags uint32

// FormatZeroData clears the complete unused data area during formatting.
const FormatZeroData FormatFlags = 1

// FormatOptions controls FAT12/16/32 creation. Zero values select the automatic
// geometry specified in docs/fat.md and enforced by the package contract tests.
type FormatOptions struct {
	Flags           FormatFlags
	Type            FormatType
	SectorSize      uint32
	ClusterSize     uint32
	ReservedSectors uint32
	FATCopies       uint32
	RootEntries     uint32
	Media           uint32
	VolumeID        uint32
	HiddenSectors   uint32
	SectorsPerTrack uint32
	Heads           uint32
	OEMCodepage     uint32
	Label           string
	MSXFloppyBoot   bool
}

type formatGeometry struct {
	typeID            FormatType
	sectorSize        uint32
	sectorsPerCluster uint32
	reservedSectors   uint32
	fatCopies         uint32
	rootEntries       uint32
	rootSectors       uint32
	fatSectors        uint32
	totalSectors      uint32
	dataStart         uint32
	clusters          uint32
	media             byte
	volumeID          uint32
	hiddenSectors     uint32
	sectorsPerTrack   uint32
	heads             uint32
	label             [11]byte
	hasLabel          bool
	msxFloppyBoot     bool
}

func formatTypeMatches(typeID FormatType, clusters uint32) bool {
	switch typeID {
	case FormatFAT12:
		return clusters <= 4085-16
	case FormatFAT16:
		return clusters >= 4085+16 && clusters <= 65525-16
	case FormatFAT32:
		return clusters >= 65525+16 && clusters <= 0x0fffffee
	default:
		return false
	}
}

func formatFATBytes(typeID FormatType, clusters uint32) uint64 {
	switch typeID {
	case FormatFAT12:
		return (uint64(clusters+2)*3 + 1) / 2
	case FormatFAT16:
		return uint64(clusters+2) * 2
	default:
		return uint64(clusters+2) * 4
	}
}

func tryFormatGeometry(options FormatOptions, typeID FormatType, totalSectors, sectorSize, sectorsPerCluster uint32) (formatGeometry, error) {
	reserved := options.ReservedSectors
	if reserved == 0 {
		if typeID == FormatFAT32 {
			reserved = 32
		} else {
			reserved = 1
		}
	}
	fatCopies := options.FATCopies
	if fatCopies == 0 {
		fatCopies = 2
	}
	rootEntries := options.RootEntries
	if typeID == FormatFAT32 {
		rootEntries = 0
	} else if rootEntries == 0 {
		if typeID == FormatFAT12 {
			rootEntries = 224
		} else {
			rootEntries = 512
		}
	}
	if reserved > sn.MaxUint16 || fatCopies > sn.MaxUint8 || rootEntries > sn.MaxUint16 ||
		(typeID == FormatFAT32 && reserved < 9) {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	rootBytes := uint64(rootEntries) * 32
	if rootBytes%uint64(sectorSize) != 0 {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	rootSectors := uint32(rootBytes / uint64(sectorSize))
	fatSectors := uint32(1)
	iterations := 0
	if sectorSize == 512 && typeID != FormatFAT12 {
		if uint64(reserved)+uint64(rootSectors) >= uint64(totalSectors) {
			return formatGeometry{}, diskfs.ErrInvalidArgument
		}
		numerator := uint64(totalSectors) - uint64(reserved) - uint64(rootSectors)
		denominator := uint64(256)*uint64(sectorsPerCluster) + uint64(fatCopies)
		if typeID == FormatFAT32 {
			denominator /= 2
		}
		fatSectors = uint32((numerator + denominator - 1) / denominator)
	} else {
		for iterations = 0; iterations < 32; iterations++ {
			overhead := uint64(reserved) + uint64(rootSectors) + uint64(fatCopies)*uint64(fatSectors)
			if overhead >= uint64(totalSectors) {
				return formatGeometry{}, diskfs.ErrInvalidArgument
			}
			clusters := uint32((uint64(totalSectors) - overhead) / uint64(sectorsPerCluster))
			needed := uint32((formatFATBytes(typeID, clusters) + uint64(sectorSize) - 1) / uint64(sectorSize))
			if needed <= fatSectors {
				break
			}
			fatSectors = needed
		}
	}
	overhead := uint64(reserved) + uint64(rootSectors) + uint64(fatCopies)*uint64(fatSectors)
	if overhead >= uint64(totalSectors) {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	clusters := uint32((uint64(totalSectors) - overhead) / uint64(sectorsPerCluster))
	needed := uint32((formatFATBytes(typeID, clusters) + uint64(sectorSize) - 1) / uint64(sectorSize))
	if iterations == 32 || needed > fatSectors || !formatTypeMatches(typeID, clusters) ||
		(typeID != FormatFAT32 && fatSectors > sn.MaxUint16) {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	return formatGeometry{
		typeID: typeID, sectorSize: sectorSize, sectorsPerCluster: sectorsPerCluster,
		reservedSectors: reserved, fatCopies: fatCopies, rootEntries: rootEntries,
		rootSectors: rootSectors, fatSectors: fatSectors, totalSectors: totalSectors,
		dataStart: uint32(overhead), clusters: clusters,
	}, nil
}

func defaultFormatSPC(typeID FormatType, totalSectors, sectorSize uint32) uint32 {
	if sectorSize != 512 {
		return 1
	}
	switch typeID {
	case FormatFAT16:
		switch {
		case totalSectors <= 8400:
			return 0
		case totalSectors <= 32680:
			return 2
		case totalSectors <= 262144:
			return 4
		case totalSectors <= 524288:
			return 8
		case totalSectors <= 1048576:
			return 16
		case totalSectors <= 2097152:
			return 32
		case totalSectors <= 4194304:
			return 64
		default:
			return 0
		}
	case FormatFAT32:
		switch {
		case totalSectors <= 66600:
			return 0
		case totalSectors <= 532480:
			return 1
		case totalSectors <= 16777216:
			return 8
		case totalSectors <= 33554432:
			return 16
		case totalSectors <= 67108864:
			return 32
		default:
			return 64
		}
	default:
		return 1
	}
}

func encodeFormatLabel(options FormatOptions) ([11]byte, bool, error) {
	codec, err := oemEncoding(options.OEMCodepage)
	if err != nil {
		return [11]byte{}, false, diskfs.ErrInvalidArgument
	}
	return encodeVolumeLabel(codec, options.Label)
}

func encodeVolumeLabel(codec oemCodec, label string) ([11]byte, bool, error) {
	result := [11]byte{' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' '}
	if label == "" {
		return result, false, nil
	}
	if !utf8.ValidString(label) {
		return result, false, diskfs.ErrInvalidArgument
	}
	upper := strings.Map(unicode.ToUpper, label)
	for _, value := range upper {
		if value != ' ' && value < 0x80 && !validSFNASCII(byte(value)) {
			return result, false, diskfs.ErrInvalidArgument
		}
	}
	encoded, err := codec.Encode([]byte(upper))
	if err != nil || len(encoded) == 0 || len(encoded) > len(result) {
		return result, false, diskfs.ErrInvalidArgument
	}
	copy(result[:], encoded)
	return result, true, nil
}

func buildFormatGeometry(size uint64, options FormatOptions) (formatGeometry, error) {
	if options.Flags&^FormatZeroData != 0 ||
		options.Type != FormatAuto && options.Type != FormatFAT12 && options.Type != FormatFAT16 && options.Type != FormatFAT32 ||
		options.Media > sn.MaxUint8 || options.Media != 0 && !validMedia(byte(options.Media)) ||
		options.SectorsPerTrack > sn.MaxUint16 || options.Heads > sn.MaxUint16 {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	sectorSize := options.SectorSize
	if sectorSize == 0 {
		sectorSize = 512
	}
	if sectorSize != 512 && sectorSize != 1024 && sectorSize != 2048 && sectorSize != 4096 {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	sectors := size / uint64(sectorSize)
	if sectors > sn.MaxUint32 {
		sectors = sn.MaxUint32
	}
	if sectors < 32 {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	clusterSize := options.ClusterSize
	if clusterSize != 0 && (clusterSize < sectorSize || clusterSize > 32768 || !powerOfTwo(clusterSize) || clusterSize%sectorSize != 0) {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	typeID := options.Type
	if typeID == FormatAuto {
		bytes := sectors * uint64(sectorSize)
		switch {
		case bytes <= 4*1024*1024:
			typeID = FormatFAT12
		case bytes < 512*1024*1024:
			typeID = FormatFAT16
		default:
			typeID = FormatFAT32
		}
	}
	spc := clusterSize / sectorSize
	if clusterSize == 0 {
		spc = defaultFormatSPC(typeID, uint32(sectors), sectorSize)
	}
	maxSPC := uint32(32768 / sectorSize)
	if spc == 0 || spc > maxSPC {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	var geometry formatGeometry
	var err error
	for {
		geometry, err = tryFormatGeometry(options, typeID, uint32(sectors), sectorSize, spc)
		if err == nil {
			break
		}
		if clusterSize != 0 || spc >= maxSPC {
			return formatGeometry{}, err
		}
		spc *= 2
	}
	if options.MSXFloppyBoot && (typeID != FormatFAT12 || options.HiddenSectors != 0) {
		return formatGeometry{}, diskfs.ErrInvalidArgument
	}
	geometry.msxFloppyBoot = options.MSXFloppyBoot
	geometry.media = 0xf8
	if options.Media != 0 {
		geometry.media = byte(options.Media)
	}
	geometry.hiddenSectors = options.HiddenSectors
	geometry.sectorsPerTrack = options.SectorsPerTrack
	if geometry.sectorsPerTrack == 0 {
		if geometry.media == 0xf0 {
			geometry.sectorsPerTrack = 18
		} else {
			geometry.sectorsPerTrack = 63
		}
	}
	geometry.heads = options.Heads
	if geometry.heads == 0 {
		if geometry.media == 0xf0 {
			geometry.heads = 2
		} else {
			geometry.heads = 255
		}
	}
	geometry.volumeID = options.VolumeID
	if geometry.volumeID == 0 {
		geometry.volumeID = 0x4d564653 ^ geometry.totalSectors ^ geometry.fatSectors<<16 ^ geometry.sectorsPerCluster<<8 ^ geometry.hiddenSectors
	}
	geometry.label, geometry.hasLabel, err = encodeFormatLabel(options)
	return geometry, err
}

func formatWrite(backing FormatTarget, offset uint64, buffer []byte) error {
	if offset > sn.MaxInt64 {
		return fs.ErrInvalid
	}
	n, err := backing.WriteAt(buffer, int64(offset))
	if n == len(buffer) {
		return nil
	}
	if err == nil {
		return io.ErrShortWrite
	}
	return err
}

func formatBootSector(geometry formatGeometry) []byte {
	buffer := make([]byte, geometry.sectorSize)
	buffer[0], buffer[2] = 0xeb, 0x90
	if geometry.typeID == FormatFAT32 {
		buffer[1] = 0x58
	} else {
		buffer[1] = 0x3c
	}
	copy(buffer[3:11], "MSWIN4.1")
	binary.LittleEndian.PutUint16(buffer[11:13], uint16(geometry.sectorSize))
	buffer[13] = byte(geometry.sectorsPerCluster)
	binary.LittleEndian.PutUint16(buffer[14:16], uint16(geometry.reservedSectors))
	buffer[16] = byte(geometry.fatCopies)
	binary.LittleEndian.PutUint16(buffer[17:19], uint16(geometry.rootEntries))
	if geometry.typeID != FormatFAT32 && geometry.totalSectors < 0x10000 {
		binary.LittleEndian.PutUint16(buffer[19:21], uint16(geometry.totalSectors))
	} else {
		binary.LittleEndian.PutUint32(buffer[32:36], geometry.totalSectors)
	}
	buffer[21] = geometry.media
	binary.LittleEndian.PutUint16(buffer[24:26], uint16(geometry.sectorsPerTrack))
	binary.LittleEndian.PutUint16(buffer[26:28], uint16(geometry.heads))
	binary.LittleEndian.PutUint32(buffer[28:32], geometry.hiddenSectors)
	extended := 36
	filesystem := "FAT12   "
	if geometry.typeID == FormatFAT32 {
		binary.LittleEndian.PutUint32(buffer[36:40], geometry.fatSectors)
		binary.LittleEndian.PutUint32(buffer[44:48], 2)
		binary.LittleEndian.PutUint16(buffer[48:50], 1)
		binary.LittleEndian.PutUint16(buffer[50:52], 6)
		extended, filesystem = 64, "FAT32   "
	} else {
		binary.LittleEndian.PutUint16(buffer[22:24], uint16(geometry.fatSectors))
		if geometry.typeID == FormatFAT16 {
			filesystem = "FAT16   "
		}
	}
	if geometry.media != 0xf0 {
		buffer[extended] = 0x80
	}
	buffer[extended+2] = 0x29
	binary.LittleEndian.PutUint32(buffer[extended+3:extended+7], geometry.volumeID)
	if geometry.hasLabel {
		copy(buffer[extended+7:extended+18], geometry.label[:])
	} else {
		copy(buffer[extended+7:extended+18], "NO NAME    ")
	}
	copy(buffer[extended+18:extended+26], filesystem)
	buffer[extended+26], buffer[extended+27] = 0xcd, 0x18
	if geometry.msxFloppyBoot {
		// The MSX Disk ROM calls the floppy boot entry at offset 1Eh.
		copy(buffer[3:11], "MSXDOS  ")
		buffer[36] = 0
		buffer[0x1e] = 0xc9
	}
	buffer[510], buffer[511] = 0x55, 0xaa
	return buffer
}

func writeFormattedVolume(ctx context.Context, backing FormatTarget, geometry formatGeometry, flags FormatFlags) error {
	zero := make([]byte, geometry.sectorSize)
	if err := formatWrite(backing, 0, zero); err != nil {
		return err
	}
	if err := backing.Sync(); err != nil {
		return err
	}
	zeroSectors := geometry.dataStart
	if flags&FormatZeroData != 0 {
		zeroSectors = geometry.totalSectors
	} else if geometry.typeID == FormatFAT32 {
		zeroSectors += geometry.sectorsPerCluster
	}
	for sector := uint32(0); sector < zeroSectors; sector++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := formatWrite(backing, uint64(sector)*uint64(geometry.sectorSize), zero); err != nil {
			return err
		}
	}
	for copyIndex := uint32(0); copyIndex < geometry.fatCopies; copyIndex++ {
		first := make([]byte, geometry.sectorSize)
		switch geometry.typeID {
		case FormatFAT12:
			first[0], first[1], first[2] = geometry.media, 0xff, 0xff
		case FormatFAT16:
			binary.LittleEndian.PutUint16(first[0:2], 0xff00|uint16(geometry.media))
			binary.LittleEndian.PutUint16(first[2:4], 0xffff)
		case FormatFAT32:
			binary.LittleEndian.PutUint32(first[0:4], 0x0fffff00|uint32(geometry.media))
			binary.LittleEndian.PutUint32(first[4:8], 0x0fffffff)
			binary.LittleEndian.PutUint32(first[8:12], 0x0fffffff)
		}
		sector := geometry.reservedSectors + copyIndex*geometry.fatSectors
		if err := formatWrite(backing, uint64(sector)*uint64(geometry.sectorSize), first); err != nil {
			return err
		}
	}
	if geometry.hasLabel {
		label := make([]byte, geometry.sectorSize)
		copy(label[:11], geometry.label[:])
		if label[0] == 0xe5 {
			label[0] = 0x05
		}
		label[11] = 0x08
		rootSector := geometry.reservedSectors + geometry.fatCopies*geometry.fatSectors
		if geometry.typeID == FormatFAT32 {
			rootSector = geometry.dataStart
		}
		if err := formatWrite(backing, uint64(rootSector)*uint64(geometry.sectorSize), label); err != nil {
			return err
		}
	}
	if geometry.typeID == FormatFAT32 {
		info := make([]byte, geometry.sectorSize)
		binary.LittleEndian.PutUint32(info[0:4], 0x41615252)
		binary.LittleEndian.PutUint32(info[484:488], 0x61417272)
		binary.LittleEndian.PutUint32(info[488:492], geometry.clusters-1)
		next := uint32(sn.MaxUint32)
		if geometry.clusters > 1 {
			next = 3
		}
		binary.LittleEndian.PutUint32(info[492:496], next)
		binary.LittleEndian.PutUint32(info[508:512], 0xaa550000)
		if err := formatWrite(backing, uint64(geometry.sectorSize), info); err != nil {
			return err
		}
		if err := formatWrite(backing, 7*uint64(geometry.sectorSize), info); err != nil {
			return err
		}
		reserved := make([]byte, geometry.sectorSize)
		reserved[510], reserved[511] = 0x55, 0xaa
		if err := formatWrite(backing, 2*uint64(geometry.sectorSize), reserved); err != nil {
			return err
		}
		if err := formatWrite(backing, 8*uint64(geometry.sectorSize), reserved); err != nil {
			return err
		}
	}
	if err := backing.Sync(); err != nil {
		return err
	}
	boot := formatBootSector(geometry)
	if geometry.typeID == FormatFAT32 {
		if err := formatWrite(backing, 6*uint64(geometry.sectorSize), boot); err != nil {
			return err
		}
		if err := backing.Sync(); err != nil {
			return err
		}
	}
	if err := formatWrite(backing, 0, boot); err != nil {
		return err
	}
	return backing.Sync()
}

// FormatTarget is the writable byte range of a single volume.
type FormatTarget interface {
	io.WriterAt
	Sync() error
}

// Format initializes a FAT volume at offset zero of backing. The caller
// supplies its size and owns the exclusive write lease on the underlying disk.
func Format(ctx context.Context, backing FormatTarget, size uint64, options FormatOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	geometry, err := buildFormatGeometry(size, options)
	if err != nil {
		return err
	}
	return writeFormattedVolume(ctx, backing, geometry, options.Flags)
}
