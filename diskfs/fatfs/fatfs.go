// Package fatfs implements FAT12, FAT16, FAT32, and VFAT volumes.
package fatfs

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"go.one-one.info/calendar"
	"go.one-one.info/calendar/civil"
	"go.one-one.info/calendar/timescale"
	wallclock "go.one-one.info/clock"
	"go.one-one.info/emulation/diskfs"
	sn "go.one-one.info/sn-go"
)

const (
	fat12 = 12
	fat16 = 16
	fat32 = 32

	nextorDirtyFlagOffset = 0x25
)

func fatClusterMarkerLimit(kind uint8) uint32 {
	switch kind {
	case fat12:
		return 0x0ff0
	case fat16:
		return 0x0fff0
	default:
		return 0x0ffffff0
	}
}

var (
	firstFATDate = calendar.MustNew(calendar.Gregorian, calendar.AnnoDomini, 1980, 1, 1)
	lastFATDate  = calendar.MustNew(calendar.Gregorian, calendar.AnnoDomini, 2107, 12, 31)
)

// Driver mounts and checks FAT12, FAT16, FAT32, and VFAT filesystems.
type Driver struct {
	clock wallclock.Clock
}

// NewDriver returns a FAT driver using the host wall clock.
func NewDriver() *Driver { return NewDriverWithClock(wallclock.System()) }

// NewDriverWithClock constructs a FAT driver whose volume mutations use
// source for creation, modification, and access timestamps. Injecting the
// wall clock keeps filesystem behavior deterministic in emulators and tests.
func NewDriverWithClock(source wallclock.Clock) *Driver {
	if source == nil {
		panic("fatfs: nil clock")
	}
	return &Driver{clock: source}
}

func (d *Driver) wallClock() wallclock.Clock {
	if d.clock == nil {
		return wallclock.System()
	}
	return d.clock
}

// Name identifies this backing filesystem.
func (*Driver) Name() string { return "fatfs" }

type entry struct {
	name         string
	cluster      uint32
	size         uint32
	attrs        byte
	createTime   time.Time
	modTime      time.Time
	accessTime   time.Time
	shortName    string
	shortRaw     [11]byte
	parent       directory
	recordStart  uint64
	recordOffset uint64
}

func (e entry) directory() bool { return e.attrs&0x10 != 0 }

// Volume is a mounted FAT12, FAT16, or FAT32 filesystem.
type Volume struct {
	openFiles        map[fileRecord]int
	reservedClusters map[uint32]bool
	sizedWriters     int
	mu               sync.Mutex
	backing          diskfs.Handle
	fatEntryBuffer   [4]byte // scratch for fatValue, protected by mu after mounting
	sectorSize       uint32
	clusterSectors   uint32
	clusterSize      uint64
	reserved         uint32
	fatCopies        uint32
	activeFAT        uint32
	mirrorFAT        bool
	undeleteFAT      bool
	fatSectors       uint32
	totalSectors     uint32
	rootEntries      uint32
	rootBase         uint32
	rootCluster      uint32
	fsInfoSector     uint32
	backupBoot       uint32
	bootFromBackup   bool
	legacyDirectory  bool // FAT12 with the original reserved bytes in its short records
	freeCount        uint32
	nextFree         uint32
	fsInfoKnown      bool
	dataStart        uint32
	maxCluster       uint32
	kind             uint8
	media            byte
	oem              oemCodec
	readOnly         bool
	closed           bool
	stateTracking    bool
	stateUpdating    bool
	hardError        bool
	clock            wallclock.Clock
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

func powerOfTwo(value uint32) bool { return value != 0 && value&(value-1) == 0 }

func validJump(boot []byte) bool {
	return (boot[0] == 0xeb && boot[2] == 0x90) || boot[0] == 0xe9
}

func bootSignature(boot []byte) bool { return boot[510] == 0x55 && boot[511] == 0xaa }

func validMedia(media byte) bool { return media == 0xf0 || media >= 0xf8 }

func parseBoot(boot []byte, size uint64) (*Volume, error) {
	if len(boot) < 512 {
		return nil, diskfs.ErrNotSupported
	}
	// MSX-DOS 2 stores VOL_ID in the PC BPB's 32-bit sector-count field.
	msxDOS2 := string(boot[0x20:0x26]) == "VOL_ID"
	// MSX-DOS 1 uses a PC loop and a Z80 entry point at 0x1e.
	msxEntry := boot[0x1e] == 0xd0 && boot[0x1f] == 0xed ||
		boot[0x1e] == 0xc3 && boot[0x1f] >= 0x21 && boot[0x20] == 0xc0
	msxDOS1 := boot[0] == 0xeb && boot[1] == 0xfe && msxEntry
	shortBPB := msxDOS1 || msxDOS2
	standardBoot := bootSignature(boot) && !shortBPB
	if (standardBoot || shortBPB) && !validJump(boot) {
		return nil, diskfs.ErrNotSupported
	}
	sectorSize := uint32(binary.LittleEndian.Uint16(boot[11:13]))
	clusterSectors := uint32(boot[13])
	reserved := uint32(binary.LittleEndian.Uint16(boot[14:16]))
	fatCopies := uint32(boot[16])
	rootEntries := uint32(binary.LittleEndian.Uint16(boot[17:19]))
	total16 := uint32(binary.LittleEndian.Uint16(boot[19:21]))
	total32 := binary.LittleEndian.Uint32(boot[32:36])
	fat16Size := uint32(binary.LittleEndian.Uint16(boot[22:24]))
	fat32Size := binary.LittleEndian.Uint32(boot[36:40])
	if shortBPB {
		if total16 == 0 || fat16Size == 0 || sectorSize != 512 {
			return nil, diskfs.ErrNotSupported
		}
		total32, fat32Size = 0, 0
	}
	if !powerOfTwo(sectorSize) || sectorSize < 512 || sectorSize > 4096 ||
		!powerOfTwo(clusterSectors) || uint64(sectorSize)*uint64(clusterSectors) > 32768 ||
		reserved == 0 || fatCopies == 0 || !validMedia(boot[21]) ||
		(standardBoot && total16 != 0 && total32 != 0) {
		return nil, diskfs.ErrNotSupported
	}
	if !standardBoot && (total16 == 0 || fat16Size == 0 || rootEntries == 0) {
		return nil, diskfs.ErrNotSupported
	}
	total := total32
	if total16 != 0 {
		total = total16
	}
	fatSize := fat32Size
	if fat16Size != 0 {
		fatSize = fat16Size
	}
	if total == 0 || fatSize == 0 || uint64(total)*uint64(sectorSize) > size {
		return nil, diskfs.ErrNotSupported
	}
	rootBytes := uint64(rootEntries) * 32
	if rootBytes%uint64(sectorSize) != 0 {
		return nil, diskfs.ErrCorrupt
	}
	rootSectors := uint32(rootBytes / uint64(sectorSize))
	metadata := uint64(reserved) + uint64(fatSize)*uint64(fatCopies) + uint64(rootSectors)
	if metadata >= uint64(total) {
		return nil, diskfs.ErrCorrupt
	}
	dataStart := uint32(metadata)
	clusters := (total - dataStart) / clusterSectors
	if shortBPB && clusters >= 4085 {
		return nil, diskfs.ErrNotSupported
	}
	volume := &Volume{
		sectorSize: sectorSize, clusterSectors: clusterSectors,
		clusterSize: uint64(sectorSize) * uint64(clusterSectors), reserved: reserved,
		fatCopies: fatCopies, fatSectors: fatSize, totalSectors: total,
		rootEntries: rootEntries, rootBase: reserved + fatSize*fatCopies,
		dataStart: dataStart, maxCluster: clusters + 2,
		mirrorFAT: true, media: boot[21], legacyDirectory: !standardBoot,
	}
	switch {
	case clusters < 4085:
		if rootEntries == 0 || fat16Size == 0 {
			return nil, diskfs.ErrNotSupported
		}
		volume.kind = fat12
	case clusters < 65525:
		if rootEntries == 0 || fat16Size == 0 {
			return nil, diskfs.ErrNotSupported
		}
		volume.kind = fat16
	default:
		if rootEntries != 0 || fat16Size != 0 || fat32Size == 0 || binary.LittleEndian.Uint16(boot[42:44]) != 0 {
			return nil, diskfs.ErrNotSupported
		}
		extFlags := binary.LittleEndian.Uint16(boot[40:42])
		if extFlags&0x80 != 0 {
			volume.mirrorFAT = false
			volume.activeFAT = uint32(extFlags & 0x0f)
			if volume.activeFAT >= fatCopies {
				return nil, diskfs.ErrCorrupt
			}
		}
		volume.rootCluster = binary.LittleEndian.Uint32(boot[44:48]) & 0x0fffffff
		volume.fsInfoSector = uint32(binary.LittleEndian.Uint16(boot[48:50]))
		volume.backupBoot = uint32(binary.LittleEndian.Uint16(boot[50:52]))
		if volume.fsInfoSector != 0 && volume.fsInfoSector >= reserved {
			return nil, diskfs.ErrCorrupt
		}
		if volume.backupBoot != 0 && (volume.backupBoot != 6 || volume.backupBoot+2 >= reserved) {
			return nil, diskfs.ErrCorrupt
		}
		if volume.fsInfoSector != 0 && volume.backupBoot != 0 &&
			volume.fsInfoSector >= volume.backupBoot && volume.fsInfoSector < volume.backupBoot+3 {
			return nil, diskfs.ErrCorrupt
		}
		volume.kind = fat32
	}
	if !standardBoot && volume.kind != fat12 {
		return nil, diskfs.ErrNotSupported
	}
	if limit := fatClusterMarkerLimit(volume.kind); volume.maxCluster > limit {
		volume.maxCluster = limit
	}
	if volume.kind == fat32 && (volume.rootCluster < 2 || volume.rootCluster >= volume.maxCluster) {
		return nil, diskfs.ErrCorrupt
	}
	var fatBytes uint64
	switch volume.kind {
	case fat12:
		fatBytes = (uint64(clusters+2)*3 + 1) / 2
	case fat16:
		fatBytes = uint64(clusters+2) * 2
	case fat32:
		fatBytes = uint64(clusters+2) * 4
	}
	if uint64(fatSize)*uint64(sectorSize) < fatBytes {
		return nil, diskfs.ErrCorrupt
	}
	// Nextor reserves the last FAT for UNDEL while its extended BPB marks
	// the disk dirty. The reserved copy still counts toward disk geometry.
	volume.undeleteFAT = volume.kind != fat32 && standardBoot && sectorSize == 512 && fatCopies > 1 &&
		string(boot[3:9]) == "NEXTOR" && boot[38]&0xfe == 0x28 && boot[nextorDirtyFlagOffset] == 1
	return volume, nil
}

func parseBootWithBackup(backing diskfs.Handle, size uint64) (*Volume, error) {
	boot := make([]byte, 512)
	if err := readFullAt(backing, boot, 0); err != nil {
		return nil, err
	}
	signed := bootSignature(boot)
	volume, primaryErr := parseBoot(boot, size)
	if primaryErr == nil {
		if !signed {
			if err := checkFloppyFAT(backing, volume); err != nil {
				return nil, err
			}
		}
		return volume, nil
	}
	for sectorSize := uint32(512); sectorSize <= 4096; sectorSize *= 2 {
		offset := uint64(6) * uint64(sectorSize)
		if offset+uint64(len(boot)) > size {
			continue
		}
		if err := readFullAt(backing, boot, int64(offset)); err != nil {
			return nil, err
		}
		candidate, err := parseBoot(boot, size)
		if err == nil && candidate.kind == fat32 && candidate.backupBoot == 6 && candidate.sectorSize == sectorSize {
			candidate.bootFromBackup = true
			return candidate, nil
		}
	}
	if signed || !errors.Is(primaryErr, diskfs.ErrNotSupported) {
		return nil, primaryErr
	}
	return probeBPBFreeFloppy(backing, size)
}

func bootTailCompatible(buffer []byte) bool {
	if len(buffer) >= 512 && buffer[510] == 0x55 && buffer[511] == 0xaa {
		return true
	}
	for _, value := range buffer {
		if value != 0 {
			return false
		}
	}
	return true
}

func (v *Volume) validateBackupBoot(maintenance bool) error {
	if v.kind != fat32 || v.backupBoot == 0 {
		return nil
	}
	primary := make([]byte, v.sectorSize)
	backup := make([]byte, v.sectorSize)
	if err := v.read(uint64(v.backupBoot)*uint64(v.sectorSize), backup); err != nil {
		return err
	}
	if backup[510] != 0x55 || backup[511] != 0xaa {
		return diskfs.ErrCorrupt
	}
	if !v.bootFromBackup {
		if err := v.read(0, primary); err != nil {
			return err
		}
		if primary[510] != 0x55 || primary[511] != 0xaa || !bytes.Equal(primary, backup) {
			return diskfs.ErrCorrupt
		}
	}
	if v.fsInfoSector == 1 && !maintenance {
		if err := v.read(uint64(v.backupBoot+v.fsInfoSector)*uint64(v.sectorSize), backup); err != nil {
			return err
		}
		if !validFSInfo(backup) {
			return diskfs.ErrCorrupt
		}
		if !v.bootFromBackup {
			if err := v.read(uint64(v.fsInfoSector)*uint64(v.sectorSize), primary); err != nil {
				return err
			}
			if !validFSInfo(primary) || !bytes.Equal(primary[:488], backup[:488]) || !bytes.Equal(primary[496:], backup[496:]) {
				return diskfs.ErrCorrupt
			}
		}
	}
	if err := v.read(uint64(v.backupBoot+2)*uint64(v.sectorSize), backup); err != nil {
		return err
	}
	if !bootTailCompatible(backup) {
		return diskfs.ErrCorrupt
	}
	if !v.bootFromBackup {
		if err := v.read(2*uint64(v.sectorSize), primary); err != nil {
			return err
		}
		if !bootTailCompatible(primary) || !bytes.Equal(primary, backup) {
			return diskfs.ErrCorrupt
		}
	}
	return nil
}

// ErrFATMirrors identifies a mismatch between enabled FAT copies.
var ErrFATMirrors = fmt.Errorf("FAT copies differ: %w", diskfs.ErrCorrupt)

// Mount opens a FAT filesystem over a bounded byte view without writing to it.
func (d *Driver) Mount(ctx context.Context, backing diskfs.Handle, codepage uint32, readOnly bool) (*Volume, error) {
	oem, err := oemEncoding(codepage)
	if err != nil {
		return nil, err
	}
	info, err := backing.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if info.Size < 512 || info.Size > sn.MaxInt64 {
		return nil, diskfs.ErrNotSupported
	}
	volume, err := parseBootWithBackup(backing, info.Size)
	if err != nil {
		return nil, err
	}
	volume.backing = backing
	volume.oem = oem
	volume.readOnly = readOnly
	volume.clock = d.wallClock()
	if err := volume.validateBackupBoot(false); err != nil {
		return nil, err
	}
	if err := volume.validateFATMirrors(); err != nil {
		return nil, err
	}
	if err := volume.validateFATHeader(); err != nil {
		return nil, err
	}
	if err := volume.loadFSInfo(); err != nil {
		return nil, err
	}
	if _, err := volume.readDirectory(volume.rootDirectory()); err != nil {
		return nil, err
	}
	return volume, nil
}

func (v *Volume) read(offset uint64, buffer []byte) error {
	if offset > uint64(v.totalSectors)*uint64(v.sectorSize) || uint64(len(buffer)) > uint64(v.totalSectors)*uint64(v.sectorSize)-offset || offset > sn.MaxInt64 {
		return diskfs.ErrCorrupt
	}
	err := readFullAt(v.backing, buffer, int64(offset))
	if err != nil {
		v.noteIOError()
	}
	return err
}

func (v *Volume) write(offset uint64, buffer []byte) error {
	if offset > uint64(v.totalSectors)*uint64(v.sectorSize) || uint64(len(buffer)) > uint64(v.totalSectors)*uint64(v.sectorSize)-offset || offset > sn.MaxInt64 {
		return diskfs.ErrCorrupt
	}
	n, err := v.backing.WriteAt(buffer, int64(offset))
	if n == len(buffer) {
		return nil
	}
	v.noteIOError()
	if err == nil {
		return io.ErrShortWrite
	}
	return err
}

func (v *Volume) syncBacking() error {
	return v.backing.Sync(context.Background())
}

func volumeStateMasks(kind uint8) (clean, hard uint32) {
	switch kind {
	case fat16:
		return 0x8000, 0x4000
	case fat32:
		return 0x08000000, 0x04000000
	default:
		return 0, 0
	}
}

func (v *Volume) updateVolumeState(setMask, clearMask uint32) error {
	if !v.stateTracking {
		return nil
	}
	v.stateUpdating = true
	defer func() { v.stateUpdating = false }()
	value, err := v.fatValue(1)
	if err != nil {
		return err
	}
	target := (value | setMask) &^ clearMask
	if target == value {
		return nil
	}
	return v.setFATValue(1, target)
}

func (v *Volume) setVolumeClean(clean bool) error {
	cleanMask, hardMask := volumeStateMasks(v.kind)
	setMask, clearMask := uint32(0), cleanMask
	if clean {
		setMask, clearMask = cleanMask, 0
	}
	if err := v.updateVolumeState(setMask, clearMask); err != nil {
		if stateErr := v.updateVolumeState(0, cleanMask|hardMask); stateErr == nil {
			v.hardError = true
		}
		return err
	}
	return nil
}

func (v *Volume) noteIOError() {
	if !v.stateTracking || v.stateUpdating || v.hardError {
		return
	}
	_, hardMask := volumeStateMasks(v.kind)
	if err := v.updateVolumeState(0, hardMask); err == nil {
		v.hardError = true
	}
}

func (v *Volume) workingFATCopies() uint32 {
	if v.undeleteFAT {
		return v.fatCopies - 1
	}
	return v.fatCopies
}

func (v *Volume) validateFATMirrors() error {
	copies := v.workingFATCopies()
	if copies < 2 || !v.mirrorFAT {
		return nil
	}
	first := make([]byte, v.sectorSize)
	other := make([]byte, v.sectorSize)
	for sector := uint32(0); sector < v.fatSectors; sector++ {
		base := uint64(v.reserved+sector) * uint64(v.sectorSize)
		if err := v.read(base, first); err != nil {
			return err
		}
		for copyIndex := uint32(1); copyIndex < copies; copyIndex++ {
			offset := uint64(v.reserved+copyIndex*v.fatSectors+sector) * uint64(v.sectorSize)
			if err := v.read(offset, other); err != nil {
				return err
			}
			if !v.equalFATSector(first, other, sector) {
				return ErrFATMirrors
			}
		}
	}
	return nil
}

func (v *Volume) validateFATHeader() error {
	first, err := v.fatValue(0)
	if err != nil {
		return err
	}
	second, err := v.fatValue(1)
	if err != nil {
		return err
	}
	var validSecond bool
	var reservedMask uint32
	switch v.kind {
	case fat12:
		reservedMask = 0x0f00
		validSecond = v.eoc(second)
	case fat16:
		reservedMask = 0xff00
		validSecond = second&0x3fff >= 0x3ff8
	default:
		reservedMask = 0x0fffff00
		validSecond = second&0x03ffffff >= 0x03fffff8
	}
	if byte(first) != v.media || first&reservedMask != reservedMask || !validSecond {
		return diskfs.ErrCorrupt
	}
	return nil
}

func equalBytes(first, second []byte) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}

func (v *Volume) equalFATSector(first, second []byte, sector uint32) bool {
	if equalBytes(first, second) {
		return true
	}
	if sector != 0 || len(first) != len(second) {
		return false
	}
	var offset, size int
	var stateMask uint32
	switch v.kind {
	case fat16:
		offset, size, stateMask = 2, 2, 0xc000
	case fat32:
		offset, size, stateMask = 4, 4, 0x0c000000
	default:
		return false
	}
	if len(first) < offset+size || !equalBytes(first[:offset], second[:offset]) || !equalBytes(first[offset+size:], second[offset+size:]) {
		return false
	}
	if size == 2 {
		return uint32(binary.LittleEndian.Uint16(first[offset:]))&^stateMask == uint32(binary.LittleEndian.Uint16(second[offset:]))&^stateMask
	}
	return binary.LittleEndian.Uint32(first[offset:])&^stateMask == binary.LittleEndian.Uint32(second[offset:])&^stateMask
}

func (v *Volume) fatPosition(cluster uint32) (uint64, int, error) {
	if cluster >= fatClusterMarkerLimit(v.kind) {
		return 0, 0, diskfs.ErrNoSpace
	}
	if cluster >= v.maxCluster {
		return 0, 0, diskfs.ErrCorrupt
	}
	var relative uint64
	var size int
	switch v.kind {
	case fat12:
		relative, size = uint64(cluster)+uint64(cluster)/2, 2
	case fat16:
		relative, size = uint64(cluster)*2, 2
	default:
		relative, size = uint64(cluster)*4, 4
	}
	return relative, size, nil
}

func (v *Volume) fatValue(cluster uint32) (uint32, error) {
	relative, size, err := v.fatPosition(cluster)
	if err != nil {
		return 0, err
	}
	offset := uint64(v.reserved+v.activeFAT*v.fatSectors)*uint64(v.sectorSize) + relative
	buffer := v.fatEntryBuffer[:size]
	if err := v.read(offset, buffer); err != nil {
		return 0, err
	}
	if v.kind == fat12 {
		value := uint32(binary.LittleEndian.Uint16(buffer))
		if cluster&1 != 0 {
			return value >> 4, nil
		}
		return value & 0x0fff, nil
	}
	if v.kind == fat16 {
		return uint32(binary.LittleEndian.Uint16(buffer)), nil
	}
	return binary.LittleEndian.Uint32(buffer) & 0x0fffffff, nil
}

func (v *Volume) setFATValue(cluster, value uint32) error {
	relative, size, err := v.fatPosition(cluster)
	if err != nil {
		return err
	}
	var mask uint32
	switch v.kind {
	case fat12:
		mask = 0x0fff
	case fat16:
		mask = 0xffff
	default:
		mask = 0x0fffffff
	}
	if value&^mask != 0 {
		return diskfs.ErrCorrupt
	}
	firstCopy, copyCount := v.activeFAT, uint32(1)
	if v.mirrorFAT {
		firstCopy, copyCount = 0, v.workingFATCopies()
	}
	type fatUpdate struct {
		offset   uint64
		original []byte
		target   []byte
	}
	updates := make([]fatUpdate, 0, copyCount)
	for copyOffset := uint32(0); copyOffset < copyCount; copyOffset++ {
		copyIndex := firstCopy + copyOffset
		offset := uint64(v.reserved+copyIndex*v.fatSectors)*uint64(v.sectorSize) + relative
		buffer := make([]byte, size)
		if err := v.read(offset, buffer); err != nil {
			return err
		}
		original := append([]byte(nil), buffer...)
		switch v.kind {
		case fat12:
			current := binary.LittleEndian.Uint16(buffer)
			if cluster&1 == 0 {
				current = current&0xf000 | uint16(value)
			} else {
				current = current&0x000f | uint16(value<<4)
			}
			binary.LittleEndian.PutUint16(buffer, current)
		case fat16:
			binary.LittleEndian.PutUint16(buffer, uint16(value))
		default:
			current := binary.LittleEndian.Uint32(buffer)
			binary.LittleEndian.PutUint32(buffer, current&0xf0000000|value)
		}
		updates = append(updates, fatUpdate{offset: offset, original: original, target: buffer})
	}
	for index, update := range updates {
		if err := v.write(update.offset, update.target); err != nil {
			rollbackErr := error(nil)
			for rollback := index; rollback >= 0; rollback-- {
				if restoreErr := v.write(updates[rollback].offset, updates[rollback].original); restoreErr != nil && rollbackErr == nil {
					rollbackErr = restoreErr
				}
			}
			if rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
	}
	return nil
}

func (v *Volume) endOfChainValue() uint32 {
	switch v.kind {
	case fat12:
		return 0x0fff
	case fat16:
		return 0xffff
	default:
		return 0x0fffffff
	}
}

func validFSInfo(buffer []byte) bool {
	return len(buffer) >= 512 && binary.LittleEndian.Uint32(buffer[0:4]) == 0x41615252 &&
		binary.LittleEndian.Uint32(buffer[484:488]) == 0x61417272 &&
		binary.LittleEndian.Uint32(buffer[508:512]) == 0xaa550000
}

func canonicalFSInfo(buffer []byte) bool {
	if !validFSInfo(buffer) {
		return false
	}
	for _, area := range [][2]int{{4, 484}, {496, 508}} {
		for _, value := range buffer[area[0]:area[1]] {
			if value != 0 {
				return false
			}
		}
	}
	return true
}

func (v *Volume) writeFSInfoAt(sector, free, next uint32, required bool) error {
	buffer := make([]byte, v.sectorSize)
	if err := v.read(uint64(sector)*uint64(v.sectorSize), buffer); err != nil {
		return err
	}
	if !validFSInfo(buffer) {
		if required {
			return diskfs.ErrCorrupt
		}
		return nil
	}
	binary.LittleEndian.PutUint32(buffer[488:492], free)
	binary.LittleEndian.PutUint32(buffer[492:496], next)
	return v.write(uint64(sector)*uint64(v.sectorSize), buffer)
}

func (v *Volume) writeFSInfo(free, next uint32) error {
	if v.kind != fat32 {
		return nil
	}
	if v.fsInfoSector == 0 {
		return nil
	}
	if err := v.writeFSInfoAt(v.fsInfoSector, free, next, true); err != nil {
		return err
	}
	if v.backupBoot != 0 && v.backupBoot != 0xffff && v.backupBoot+v.fsInfoSector < v.reserved {
		return v.writeFSInfoAt(v.backupBoot+v.fsInfoSector, free, next, false)
	}
	return nil
}

func (v *Volume) scanFreeClusters() (uint32, uint32, error) {
	var count uint32
	next := uint32(sn.MaxUint32)
	for cluster := uint32(2); cluster < v.maxCluster; cluster++ {
		value, err := v.fatValue(cluster)
		if err != nil {
			return 0, 0, err
		}
		if value == 0 {
			count++
			if next == sn.MaxUint32 {
				next = cluster
			}
		}
	}
	return count, next, nil
}

// FreeBytes reports the available space in the mounted FAT volume.
func (v *Volume) FreeBytes(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return 0, fs.ErrClosed
	}
	free, _, err := v.scanFreeClusters()
	return uint64(free) * v.clusterSize, err
}

// TotalBytes reports the size of the FAT data area, excluding metadata.
func (v *Volume) TotalBytes(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return 0, fs.ErrClosed
	}
	return uint64(v.maxCluster-2) * v.clusterSize, nil
}

// FATGeometry returns a snapshot of the on-disk layout without granting raw access.
func (v *Volume) FATGeometry(ctx context.Context) (diskfs.FATGeometry, error) {
	if err := ctx.Err(); err != nil {
		return diskfs.FATGeometry{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return diskfs.FATGeometry{}, fs.ErrClosed
	}
	return v.geometry()
}

// MirroredFATPair returns the offset and size in bytes of the first of
// two mirrored FAT16 or FAT32 tables.
func (v *Volume) MirroredFATPair() (offset, size int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.kind == fat12 || !v.mirrorFAT || v.workingFATCopies() != 2 {
		return 0, 0
	}
	return int64(v.reserved) * int64(v.sectorSize), int64(v.fatSectors) * int64(v.sectorSize)
}

func (v *Volume) geometry() (diskfs.FATGeometry, error) {
	geometry := diskfs.FATGeometry{
		FATBits: v.kind, Media: v.media, SectorSize: v.sectorSize, ClusterSectors: v.clusterSectors,
		Reserved: v.reserved, FATCopies: v.fatCopies, FATSectors: v.fatSectors,
		RootEntries: v.rootEntries, RootStart: v.rootBase, DataStart: v.dataStart, DataClusters: v.maxCluster - 2,
		Sectors: v.totalSectors, VolumeID: sn.MaxUint32,
	}
	if v.kind == fat32 {
		return geometry, nil
	}
	var bpb [0x3e]byte
	if err := v.read(0, bpb[:]); err != nil {
		return diskfs.FATGeometry{}, err
	}
	switch {
	case string(bpb[0x20:0x26]) == "VOL_ID":
		geometry.Dirty = bpb[0x26]
		geometry.VolumeID = binary.LittleEndian.Uint32(bpb[0x27:0x2b])
	case bpb[0x26]&0x28 == 0x28 && string(bpb[0x36:0x3a]) == "FAT1":
		geometry.Dirty = bpb[0x25]
		geometry.VolumeID = binary.LittleEndian.Uint32(bpb[0x27:0x2b])
	}
	return geometry, nil
}

// FATAllocation captures the counts and FAT bytes under the same lock.
func (v *Volume) FATAllocation(ctx context.Context) (diskfs.FATAllocation, error) {
	var allocation diskfs.FATAllocation
	if err := ctx.Err(); err != nil {
		return allocation, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return allocation, fs.ErrClosed
	}
	if v.sectorSize != uint32(len(allocation.FirstSector)) || v.kind == fat32 {
		return allocation, diskfs.ErrNotSupported
	}
	geometry, err := v.geometry()
	if err != nil {
		return allocation, err
	}
	free, _, err := v.scanFreeClusters()
	if err != nil {
		return allocation, err
	}
	first := v.reserved + v.activeFAT*v.fatSectors
	data := allocation.FirstSector[:]
	// Twelve 512-byte sectors hold every addressable FAT12 entry.
	if v.kind == fat12 && v.fatSectors <= 12 {
		allocation.FAT12 = make([]byte, v.fatSectors*v.sectorSize)
		data = allocation.FAT12
	}
	if err := v.read(uint64(first)*uint64(v.sectorSize), data); err != nil {
		return diskfs.FATAllocation{}, err
	}
	copy(allocation.FirstSector[:], data)
	allocation.Geometry, allocation.FreeClusters = geometry, free
	return allocation, nil
}

// VolumeLabel returns the padded OEM name from the FAT root directory.
func (v *Volume) VolumeLabel(ctx context.Context) ([11]byte, error) {
	var label [11]byte
	if err := ctx.Err(); err != nil {
		return label, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return label, fs.ErrClosed
	}
	data, err := v.directoryData(v.rootDirectory())
	if err != nil {
		return label, err
	}
	for offset := 0; offset+32 <= len(data); offset += 32 {
		record := data[offset : offset+32]
		if record[0] == 0 {
			break
		}
		if record[0] != 0xe5 && record[11] == 0x08 {
			copy(label[:], record[:11])
			if label[0] == 0x05 {
				label[0] = 0xe5
			}
			return label, nil
		}
	}
	return label, diskfs.ErrNotExist
}

func (v *Volume) findNextFree(start uint32) (uint32, error) {
	if start < 2 || start >= v.maxCluster {
		start = 2
	}
	for cluster := start; cluster < v.maxCluster; cluster++ {
		value, err := v.fatValue(cluster)
		if err != nil {
			return 0, err
		}
		if value == 0 {
			return cluster, nil
		}
	}
	for cluster := uint32(2); cluster < start; cluster++ {
		value, err := v.fatValue(cluster)
		if err != nil {
			return 0, err
		}
		if value == 0 {
			return cluster, nil
		}
	}
	return sn.MaxUint32, nil
}

func (v *Volume) loadFSInfo() error {
	if v.kind != fat32 || v.fsInfoSector == 0 {
		return nil
	}
	// Geometry recovered from the backup boot sector is intentionally
	// conservative: neither the damaged primary metadata nor recovery hints
	// are authoritative enough to rewrite. Allocation falls back to scanning.
	if v.bootFromBackup {
		v.fsInfoSector = 0
		return nil
	}
	buffer := make([]byte, v.sectorSize)
	if err := v.read(uint64(v.fsInfoSector)*uint64(v.sectorSize), buffer); err != nil {
		return err
	}
	if !validFSInfo(buffer) {
		return diskfs.ErrCorrupt
	}
	// Reserved bytes are required to be zero for the cached values to be
	// trustworthy. A structurally recognizable but noncanonical FSInfo sector
	// remains mountable and is left byte-for-byte untouched.
	if !canonicalFSInfo(buffer) {
		v.fsInfoSector = 0
		return nil
	}
	free := binary.LittleEndian.Uint32(buffer[488:492])
	next := binary.LittleEndian.Uint32(buffer[492:496])
	if free == sn.MaxUint32 || free > v.maxCluster-2 {
		var err error
		free, next, err = v.scanFreeClusters()
		if err != nil {
			return err
		}
	} else if next != sn.MaxUint32 {
		value, err := v.fatValue(next)
		if next < 2 || next >= v.maxCluster || err != nil || value != 0 {
			next, err = v.findNextFree(2)
			if err != nil {
				return err
			}
		}
	}
	v.freeCount, v.nextFree, v.fsInfoKnown = free, next, true
	return nil
}

func (v *Volume) invalidateFSInfo() error {
	v.fsInfoKnown = false
	return v.writeFSInfo(sn.MaxUint32, sn.MaxUint32)
}

func (v *Volume) eoc(value uint32) bool {
	switch v.kind {
	case fat12:
		return value >= 0x0ff8
	case fat16:
		return value >= 0xfff8
	default:
		return value >= 0x0ffffff8
	}
}

func (v *Volume) chain(start uint32) ([]uint32, error) {
	if start < 2 || start >= v.maxCluster {
		return nil, diskfs.ErrCorrupt
	}
	result := make([]uint32, 0)
	seen := make(map[uint32]struct{})
	cluster := start
	for {
		if cluster < 2 || cluster >= v.maxCluster {
			return nil, diskfs.ErrCorrupt
		}
		if _, exists := seen[cluster]; exists {
			return nil, diskfs.ErrCorrupt
		}
		seen[cluster] = struct{}{}
		result = append(result, cluster)
		next, err := v.fatValue(cluster)
		if err != nil {
			return nil, err
		}
		if v.eoc(next) {
			return result, nil
		}
		if next < 2 || next >= v.maxCluster {
			return nil, diskfs.ErrCorrupt
		}
		cluster = next
	}
}

func (v *Volume) exactFileChain(item entry) ([]uint32, error) {
	if item.size == 0 {
		if item.cluster != 0 {
			return nil, diskfs.ErrFileAllocation
		}
		return nil, nil
	}
	count := clustersForSize(uint64(item.size), v.clusterSize)
	if count > uint64(v.maxCluster-2) {
		return nil, diskfs.ErrFileAllocation
	}
	chain := make([]uint32, count)
	cluster := item.cluster
	for index := range chain {
		if cluster < 2 || cluster >= v.maxCluster {
			return nil, diskfs.ErrFileAllocation
		}
		chain[index] = cluster
		next, err := v.fatValue(cluster)
		if err != nil {
			return nil, err
		}
		last := index == len(chain)-1
		if last {
			if !v.eoc(next) {
				return nil, diskfs.ErrFileAllocation
			}
			continue
		}
		if v.eoc(next) || next < 2 || next >= v.maxCluster {
			return nil, diskfs.ErrFileAllocation
		}
		cluster = next
	}
	return chain, nil
}

// clusterOwners returns the number of directory entries which own each
// allocated cluster. The FAT permits read-only access to cross-linked files,
// but a mutation must never free or overwrite a cluster owned by another
// file or directory.
func (v *Volume) clusterOwners() (map[uint32]uint32, error) {
	owners := make(map[uint32]uint32)
	visitedDirectories := make(map[uint32]bool)
	claim := func(start uint32) error {
		chain, err := v.chain(start)
		if err != nil {
			return err
		}
		for _, cluster := range chain {
			owners[cluster]++
		}
		return nil
	}

	root := v.rootDirectory()
	if !root.fixed {
		if err := claim(root.cluster); err != nil {
			return nil, err
		}
		visitedDirectories[root.cluster] = true
	}
	var walk func(directory) error
	walk = func(dir directory) error {
		entries, err := v.readDirectory(dir)
		if err != nil {
			return err
		}
		for _, item := range entries {
			if item.cluster != 0 {
				if err := claim(item.cluster); err != nil {
					return err
				}
			}
			if !item.directory() {
				continue
			}
			if item.cluster == 0 {
				return diskfs.ErrCorrupt
			}
			if visitedDirectories[item.cluster] {
				continue
			}
			visitedDirectories[item.cluster] = true
			if err := walk(directory{cluster: item.cluster}); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return owners, nil
}

func (v *Volume) requireExclusiveChain(chain []uint32) error {
	if len(chain) == 0 {
		return nil
	}
	owners, err := v.clusterOwners()
	if err != nil {
		return err
	}
	for _, cluster := range chain {
		if owners[cluster] != 1 {
			return diskfs.ErrCorrupt
		}
	}
	return nil
}

func (v *Volume) requireExclusiveDirectory(dir directory) error {
	if dir.fixed {
		return nil
	}
	chain, err := v.chain(dir.cluster)
	if err != nil {
		return err
	}
	return v.requireExclusiveChain(chain)
}

func (v *Volume) clusterOffset(cluster uint32) uint64 {
	return uint64(v.dataStart)*uint64(v.sectorSize) + uint64(cluster-2)*v.clusterSize
}

type directory struct {
	fixed   bool
	cluster uint32
}

func (v *Volume) rootDirectory() directory {
	return directory{fixed: v.kind != fat32, cluster: v.rootCluster}
}

func (v *Volume) directoryData(dir directory) ([]byte, error) {
	if dir.fixed {
		buffer := make([]byte, uint64(v.rootEntries)*32)
		if err := v.read(uint64(v.rootBase)*uint64(v.sectorSize), buffer); err != nil {
			return nil, err
		}
		return buffer, nil
	}
	chain, err := v.chain(dir.cluster)
	if err != nil {
		return nil, err
	}
	buffer := make([]byte, uint64(len(chain))*v.clusterSize)
	for index, cluster := range chain {
		start := uint64(index) * v.clusterSize
		if err := v.read(v.clusterOffset(cluster), buffer[start:start+v.clusterSize]); err != nil {
			return nil, err
		}
	}
	return buffer, nil
}

func (v *Volume) writeDirectoryAt(dir directory, offset uint64, buffer []byte) error {
	if len(buffer) == 0 {
		return nil
	}
	if dir.fixed {
		capacity := uint64(v.rootEntries) * 32
		if offset > capacity || uint64(len(buffer)) > capacity-offset {
			return diskfs.ErrCorrupt
		}
		return v.write(uint64(v.rootBase)*uint64(v.sectorSize)+offset, buffer)
	}
	chain, err := v.chain(dir.cluster)
	if err != nil {
		return err
	}
	capacity := uint64(len(chain)) * v.clusterSize
	if offset > capacity || uint64(len(buffer)) > capacity-offset {
		return diskfs.ErrCorrupt
	}
	position := offset
	for len(buffer) != 0 {
		chainIndex := position / v.clusterSize
		within := position % v.clusterSize
		chunk := v.clusterSize - within
		if uint64(len(buffer)) < chunk {
			chunk = uint64(len(buffer))
		}
		if err := v.write(v.clusterOffset(chain[chainIndex])+within, buffer[:chunk]); err != nil {
			return err
		}
		buffer = buffer[chunk:]
		position += chunk
	}
	return nil
}

func sfnChecksum(name []byte) byte {
	var checksum byte
	for _, value := range name[:11] {
		checksum = (checksum>>1 | checksum<<7) + value
	}
	return checksum
}

func validSFNASCII(value byte) bool {
	if value > 127 {
		return true
	}
	return value >= '0' && value <= '9' || value >= 'A' && value <= 'Z' ||
		value >= 'a' && value <= 'z' || strings.ContainsRune(" $%'-_@~`!(){}^#&", rune(value))
}

func validLFNRune(value rune) bool {
	if value > 127 {
		return true
	}
	return validSFNASCII(byte(value)) || strings.ContainsRune(".+,;=[]", value)
}

func normalizeFATName(name string) (string, []uint16, error) {
	if !utf8.ValidString(name) {
		return "", nil, diskfs.ErrInvalidName
	}
	name = strings.TrimLeft(name, " ")
	name = strings.TrimRight(name, " .")
	if name == "" || name == "." || name == ".." {
		return "", nil, diskfs.ErrInvalidName
	}
	for _, value := range name {
		if !validLFNRune(value) {
			return "", nil, diskfs.ErrInvalidName
		}
	}
	units := utf16.Encode([]rune(name))
	if len(units) == 0 || len(units) > 255 {
		return "", nil, diskfs.ErrInvalidName
	}
	return name, units, nil
}

func (v *Volume) encodeSFNRune(value rune) ([]byte, bool) {
	upper := unicode.ToUpper(value)
	encoded, err := v.oem.Encode([]byte(string(upper)))
	if err != nil || len(encoded) == 0 || len(encoded) > 2 {
		return []byte{'_'}, false
	}
	if len(encoded) == 1 && (encoded[0] == ' ' || !validSFNASCII(encoded[0])) {
		return []byte{'_'}, false
	}
	return encoded, true
}

func appendSFNPart(v *Volume, destination []byte, name string) (int, bool) {
	position := 0
	exact := true
	for _, value := range name {
		encoded, valid := v.encodeSFNRune(value)
		if !valid {
			exact = false
		}
		if position+len(encoded) > len(destination) {
			return position, false
		}
		copy(destination[position:], encoded)
		position += len(encoded)
	}
	return position, exact
}

func caseFlags(name string) (lower, upper bool) {
	for _, value := range name {
		toUpper, toLower := unicode.ToUpper(value), unicode.ToLower(value)
		if value != toUpper {
			lower = true
		} else if value != toLower {
			upper = true
		}
	}
	return lower, upper
}

func (v *Volume) shortNameCandidate(name string) (result [11]byte, ntres byte, fits, needsLFN bool) {
	for index := range result {
		result[index] = ' '
	}
	if strings.Count(name, ".") > 1 {
		return result, 0, false, true
	}
	base, extension := name, ""
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		base, extension = name[:dot], name[dot+1:]
	}
	if base == "" {
		return result, 0, false, true
	}
	baseLength, baseExact := appendSFNPart(v, result[:8], base)
	_, extensionExact := appendSFNPart(v, result[8:], extension)
	if baseLength == 0 || !baseExact || !extensionExact {
		return result, 0, false, true
	}
	if result[0] == 0xe5 {
		result[0] = 0x05
	}
	baseLower, baseUpper := caseFlags(base)
	extensionLower, extensionUpper := caseFlags(extension)
	if baseLower && baseUpper || extensionLower && extensionUpper {
		return result, 0, true, true
	}
	if baseLower {
		ntres |= 0x08
	}
	if extensionLower {
		ntres |= 0x10
	}
	return result, ntres, true, false
}

func (v *Volume) basisSFN(name string) ([11]byte, error) {
	var result [11]byte
	for index := range result {
		result[index] = ' '
	}
	start := strings.TrimLeft(name, " .")
	baseEnd := strings.IndexByte(start, '.')
	base := start
	if baseEnd >= 0 {
		base = start[:baseEnd]
	}
	position := 0
	for _, value := range base {
		if value == ' ' {
			continue
		}
		encoded, _ := v.encodeSFNRune(value)
		if position+len(encoded) > 8 {
			break
		}
		copy(result[position:], encoded)
		position += len(encoded)
	}
	if position == 0 {
		return result, diskfs.ErrInvalidName
	}
	extensionStart := -1
	for index := 0; index < len(start); index++ {
		if start[index] != '.' {
			continue
		}
		if strings.Trim(start[index+1:], " .") != "" {
			extensionStart = index + 1
		}
	}
	if extensionStart >= 0 {
		position = 8
		for _, value := range start[extensionStart:] {
			if value == ' ' {
				continue
			}
			encoded, _ := v.encodeSFNRune(value)
			if position+len(encoded) > 11 {
				break
			}
			copy(result[position:], encoded)
			position += len(encoded)
		}
	}
	if result[0] == 0xe5 {
		result[0] = 0x05
	}
	return result, nil
}

func appendSFNTail(v *Volume, basis [11]byte, tail int) [11]byte {
	digits := []byte(strconv.Itoa(tail))
	limit := 8 - len(digits) - 1
	position := 0
	for position < limit && basis[position] != ' ' {
		length := 0
		for candidate := 1; candidate <= 2 && position+candidate <= 8; candidate++ {
			decoded, err := v.oem.Decode(basis[position : position+candidate])
			if err == nil && utf8.RuneCount(decoded) == 1 {
				length = candidate
				break
			}
		}
		if length == 0 {
			break
		}
		if position+length > limit {
			break
		}
		position += length
	}
	basis[position] = '~'
	copy(basis[position+1:], digits)
	for index := position + 1 + len(digits); index < 8; index++ {
		basis[index] = ' '
	}
	return basis
}

func utcCivil(value time.Time) (civil.Time, error) {
	ticks, err := timescale.FromTime(value)
	if err != nil {
		return civil.Time{}, err
	}
	return civil.FromTicks(ticks, civil.ScaleUTC(0)), nil
}

func fatTimestamp(value time.Time) (date uint16, clock uint16, tenth byte) {
	stamp, err := utcCivil(value)
	if err != nil {
		if value.Year() > 2107 {
			stamp = civil.Time{
				Date:  lastFATDate,
				Hours: 23, Minutes: 59, Seconds: 59, Dus: 9_900_000, Scale: civil.ScaleUTC(0),
			}
		} else {
			stamp = civil.Time{Date: firstFATDate, Scale: civil.ScaleUTC(0)}
		}
	}
	year := stamp.Date.Year()
	if stamp.Date.Era() != calendar.AnnoDomini || year < 1980 {
		stamp = civil.Time{Date: firstFATDate, Scale: civil.ScaleUTC(0)}
		year = 1980
	} else if year > 2107 {
		stamp = civil.Time{
			Date:  lastFATDate,
			Hours: 23, Minutes: 59, Seconds: 59, Dus: 9_900_000, Scale: civil.ScaleUTC(0),
		}
		year = 2107
	}
	second := stamp.Seconds
	if second > 59 {
		second = 59
	}
	date = uint16(year-1980)<<9 | uint16(stamp.Date.Month())<<5 | uint16(stamp.Date.Day())
	clock = uint16(stamp.Hours)<<11 | uint16(stamp.Minutes)<<5 | uint16(second/2)
	tenth = byte(stamp.Dus/100_000) + byte(second&1)*100
	return date, clock, tenth
}

func checkedFATTimestamp(value time.Time) (date uint16, clock uint16, tenth byte, err error) {
	if value.IsZero() {
		return 0, 0, 0, fs.ErrInvalid
	}
	stamp, convertErr := utcCivil(value)
	if convertErr != nil || stamp.Date.Era() != calendar.AnnoDomini || stamp.Date.Year() < 1980 || stamp.Date.Year() > 2107 {
		return 0, 0, 0, fs.ErrInvalid
	}
	date, clock, tenth = fatTimestamp(value)
	return date, clock, tenth, nil
}

func (v *Volume) now() time.Time {
	source := v.clock
	if source == nil {
		source = wallclock.System()
	}
	return source.Now()
}

func putLFNUnits(record []byte, units []uint16) {
	offsets := [...]int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
	for index, offset := range offsets {
		binary.LittleEndian.PutUint16(record[offset:offset+2], units[index])
	}
}

func (v *Volume) nameRecords(name string, used map[[11]byte]bool, requested [11]byte) (string, [11]byte, []byte, error) {
	name, units, err := normalizeFATName(name)
	if err != nil {
		return "", [11]byte{}, nil, err
	}
	short, ntres, fits, needsLFN := v.shortNameCandidate(name)
	if requested != ([11]byte{}) && !used[requested] && (!fits || short != requested) {
		short, ntres, fits, needsLFN = requested, 0, true, true
	}
	if used[short] && !needsLFN {
		return "", [11]byte{}, nil, fs.ErrExist
	}
	if !fits || used[short] {
		basis, err := v.basisSFN(name)
		if err != nil {
			return "", [11]byte{}, nil, err
		}
		found := false
		for tail := 1; tail <= 999999; tail++ {
			candidate := appendSFNTail(v, basis, tail)
			if !used[candidate] {
				short, found = candidate, true
				break
			}
		}
		if !found {
			return "", [11]byte{}, nil, diskfs.ErrNoSpace
		}
		ntres = 0
	}

	lfnCount := 0
	if needsLFN || v.legacyDirectory && ntres != 0 {
		lfnCount = (len(units) + 12) / 13
	}
	records := make([]byte, (lfnCount+1)*32)
	checksum := sfnChecksum(short[:])
	if lfnCount != 0 {
		padded := make([]uint16, lfnCount*13)
		for index := range padded {
			padded[index] = 0xffff
		}
		copy(padded, units)
		if len(units) < len(padded) {
			padded[len(units)] = 0
		}
		for diskIndex := 0; diskIndex < lfnCount; diskIndex++ {
			ordinal := lfnCount - diskIndex
			record := records[diskIndex*32 : (diskIndex+1)*32]
			record[0] = byte(ordinal)
			if ordinal == lfnCount {
				record[0] |= 0x40
			}
			record[11], record[12], record[13] = 0x0f, 0, checksum
			putLFNUnits(record, padded[(ordinal-1)*13:ordinal*13])
		}
	}
	sfn := records[lfnCount*32:]
	copy(sfn[:11], short[:])
	sfn[11] = 0x20
	date, clock, tenth := fatTimestamp(v.now())
	if !v.legacyDirectory {
		sfn[12], sfn[13] = ntres, tenth
		binary.LittleEndian.PutUint16(sfn[14:16], clock)
		binary.LittleEndian.PutUint16(sfn[16:18], date)
		binary.LittleEndian.PutUint16(sfn[18:20], date)
	}
	binary.LittleEndian.PutUint16(sfn[22:24], clock)
	binary.LittleEndian.PutUint16(sfn[24:26], date)
	return name, short, records, nil
}

type directoryReservation struct {
	offset    uint64
	atEnd     bool
	oldData   []byte
	added     []uint32
	oldTail   uint32
	oldLength uint64
}

func (v *Volume) reserveDirectory(dir directory, records int) (directoryReservation, error) {
	data, err := v.directoryData(dir)
	if err != nil {
		return directoryReservation{}, err
	}
	runStart, runLength, runAtEnd := 0, 0, false
	ended := false
	for offset := 0; offset+32 <= len(data); offset += 32 {
		record := data[offset : offset+32]
		if record[0] == 0 {
			ended = true
		}
		if ended || record[0] == 0xe5 {
			if runLength == 0 {
				runStart, runAtEnd = offset, ended
			}
			runLength++
			if runLength >= records {
				if uint64(runStart/32)+uint64(records) > 0x10000 {
					return directoryReservation{}, diskfs.ErrNoSpace
				}
				return directoryReservation{offset: uint64(runStart), atEnd: runAtEnd, oldData: data, oldLength: uint64(len(data))}, nil
			}
		} else {
			runLength = 0
			runAtEnd = false
		}
	}
	if dir.fixed {
		return directoryReservation{}, diskfs.ErrDirectoryFull
	}
	if runLength == 0 {
		runStart = len(data)
	}
	if uint64(runStart/32)+uint64(records) > 0x10000 {
		return directoryReservation{}, diskfs.ErrNoSpace
	}
	neededBytes := uint64(records-runLength) * 32
	neededClusters := clustersForSize(neededBytes, v.clusterSize)
	added, err := v.allocateClusters(neededClusters)
	if err != nil {
		return directoryReservation{}, err
	}
	rollbackAdded := func(original error, oldTail uint32) error {
		var rollbackErr error
		if oldTail != 0 {
			if err := v.setFATValue(oldTail, v.endOfChainValue()); err != nil {
				rollbackErr = err
			}
		}
		if err := v.freeClusters(added); err != nil {
			rollbackErr = err
		}
		if err := v.syncBacking(); err != nil {
			rollbackErr = err
		}
		if rollbackErr != nil {
			return rollbackErr
		}
		return original
	}
	chain, err := v.chain(dir.cluster)
	if err != nil {
		return directoryReservation{}, rollbackAdded(err, 0)
	}
	oldTail := chain[len(chain)-1]
	if err := v.setFATValue(oldTail, added[0]); err != nil {
		return directoryReservation{}, rollbackAdded(err, oldTail)
	}
	return directoryReservation{
		offset: uint64(runStart), atEnd: true, oldData: data, added: added,
		oldTail: oldTail, oldLength: uint64(len(data)),
	}, nil
}

func (v *Volume) rollbackDirectory(dir directory, reservation directoryReservation) error {
	start := min(reservation.offset, reservation.oldLength)
	return v.restoreDirectory(dir, reservation, reservation.oldData[start:reservation.oldLength])
}

func (v *Volume) restoreDirectory(dir directory, reservation directoryReservation, records []byte) error {
	var rollbackErr error
	if len(records) != 0 {
		rollbackErr = v.writeDirectoryAt(dir, reservation.offset, records)
	}
	if len(reservation.added) != 0 {
		if err := v.setFATValue(reservation.oldTail, v.endOfChainValue()); err != nil {
			rollbackErr = err
		}
		if err := v.freeClusters(reservation.added); err != nil {
			rollbackErr = err
		}
	}
	return rollbackErr
}

func sameEntry(first, second entry) bool {
	return sameDirectory(first.parent, second.parent) && first.recordOffset == second.recordOffset
}

func ignoredEntry(item entry, ignored []entry) bool {
	for _, candidate := range ignored {
		if sameEntry(item, candidate) {
			return true
		}
	}
	return false
}

// requestedSFNSpelling returns the volume's spelling of a legal raw DOS name.
func (v *Volume) requestedSFNSpelling(raw [11]byte) string {
	var record [32]byte
	copy(record[:11], raw[:])
	if raw[0] == '.' || !v.validSFNName(record[:]) {
		return ""
	}
	name, _ := v.decodeSFN(record[:])
	return name
}

// createNodePreferred may publish a shorter replacement over the complete
// record group of preferred. The returned byte slice is the original group
// and lets Rename restore it if a later part of the transaction fails.
func (v *Volume) createNodePreferred(dir directory, name string, attrs byte, cluster, size uint32, template []byte, ignored []entry, preferred *entry, requested [11]byte, initialize func() (uint32, error)) (entry, string, []byte, error) {
	normalized, _, err := normalizeFATName(name)
	if err != nil {
		return entry{}, "", nil, err
	}
	requestedName := v.requestedSFNSpelling(requested)
	entries, err := v.readDirectory(dir)
	if err != nil {
		return entry{}, "", nil, err
	}
	used := make(map[[11]byte]bool, len(entries))
	for _, item := range entries {
		if ignoredEntry(item, ignored) {
			continue
		}
		used[item.shortRaw] = true
		if strings.EqualFold(item.name, normalized) || strings.EqualFold(item.shortName, normalized) {
			return entry{}, "", nil, fs.ErrExist
		}
		if requestedName != "" && (strings.EqualFold(item.name, requestedName) || strings.EqualFold(item.shortName, requestedName)) {
			requestedName = ""
		}
	}
	if requestedName == "" {
		requested = [11]byte{}
	}
	data, err := v.directoryData(dir)
	if err != nil {
		return entry{}, "", nil, err
	}
	for offset := 0; offset+32 <= len(data); offset += 32 {
		record := data[offset : offset+32]
		if record[0] == 0 {
			break
		}
		if record[0] == 0xe5 || record[11] == 0x0f {
			continue
		}
		ignore := false
		for _, item := range ignored {
			if sameDirectory(dir, item.parent) && uint64(offset) == item.recordOffset {
				ignore = true
				break
			}
		}
		if ignore {
			continue
		}
		var raw [11]byte
		copy(raw[:], record[:11])
		used[raw] = true
	}
	_, _, records, err := v.nameRecords(normalized, used, requested)
	if err != nil {
		return entry{}, "", nil, err
	}
	sfn := records[len(records)-32:]
	ntres := sfn[12]
	if template != nil {
		if len(template) != 32 {
			return entry{}, "", nil, diskfs.ErrCorrupt
		}
		copy(sfn[11:], template[11:])
		sfn[11] = attrs
		if !v.legacyDirectory {
			sfn[12] = ntres
		}
	} else {
		sfn[11] = attrs
	}
	binary.LittleEndian.PutUint32(sfn[28:32], size)
	var reservation directoryReservation
	var reused []byte
	payload := records
	if preferred != nil && sameDirectory(dir, preferred.parent) &&
		preferred.recordStart <= preferred.recordOffset && preferred.recordOffset+32 <= uint64(len(data)) {
		groupLength := preferred.recordOffset - preferred.recordStart + 32
		if uint64(len(records)) <= groupLength {
			reused = append([]byte(nil), data[preferred.recordStart:preferred.recordOffset+32]...)
			payload = make([]byte, groupLength)
			copy(payload, records)
			for offset := len(records); offset < len(payload); offset += 32 {
				payload[offset] = 0xe5
			}
			reservation = directoryReservation{
				offset: preferred.recordStart, oldData: data, oldLength: uint64(len(data)),
			}
		}
	}
	if reused == nil {
		reservation, err = v.reserveDirectory(dir, len(records)/32)
		if err != nil {
			return entry{}, "", nil, err
		}
	}
	rollback := func(original error) error {
		rollbackErr := v.rollbackDirectory(dir, reservation)
		if syncErr := v.syncBacking(); syncErr != nil {
			rollbackErr = syncErr
		}
		if rollbackErr != nil {
			return rollbackErr
		}
		return original
	}
	if len(reservation.added) != 0 {
		if err := v.syncBacking(); err != nil {
			return entry{}, "", nil, rollback(err)
		}
	}
	if initialize != nil {
		cluster, err = initialize()
		if err != nil {
			return entry{}, "", nil, rollback(err)
		}
	}
	v.setRecordCluster(payload[len(records)-32:len(records)], cluster)
	if err := v.writeDirectoryAt(dir, reservation.offset, payload); err != nil {
		return entry{}, "", nil, rollback(err)
	}
	if reservation.atEnd {
		next := reservation.offset + uint64(len(records))
		capacity := reservation.oldLength + uint64(len(reservation.added))*v.clusterSize
		if next+32 <= capacity {
			if err := v.writeDirectoryAt(dir, next, make([]byte, 32)); err != nil {
				return entry{}, "", nil, rollback(err)
			}
		}
	}
	entries, err = v.readDirectory(dir)
	if err != nil {
		return entry{}, "", nil, rollback(err)
	}
	wantedOffset := reservation.offset + uint64(len(records)-32)
	for _, item := range entries {
		if item.recordOffset == wantedOffset {
			return item, normalized, reused, nil
		}
	}
	return entry{}, "", nil, rollback(diskfs.ErrCorrupt)
}

func (v *Volume) createFile(dir directory, name string, requested [11]byte) (entry, string, error) {
	item, normalized, _, err := v.createNodePreferred(dir, name, 0x20, 0, 0, nil, nil, nil, requested, nil)
	if err != nil {
		return entry{}, "", err
	}
	if err := v.syncBacking(); err != nil {
		rollbackErr := error(nil)
		if _, deleteErr := v.markEntryDeleted(item); deleteErr != nil {
			rollbackErr = deleteErr
		}
		if syncErr := v.syncBacking(); syncErr != nil {
			rollbackErr = syncErr
		}
		if rollbackErr != nil {
			return entry{}, "", rollbackErr
		}
		return entry{}, "", err
	}
	return item, normalized, nil
}

func (v *Volume) decodeSFN(record []byte) (string, error) {
	baseBytes := bytesTrimRightSpace(record[:8])
	extensionBytes := bytesTrimRightSpace(record[8:11])
	if len(baseBytes) != 0 && baseBytes[0] == 0x05 {
		baseBytes = append([]byte(nil), baseBytes...)
		baseBytes[0] = 0xe5
	}
	base, err := v.oem.Decode(baseBytes)
	if err != nil {
		return "", diskfs.ErrCorrupt
	}
	extension, err := v.oem.Decode(extensionBytes)
	if err != nil {
		return "", diskfs.ErrCorrupt
	}
	if !v.legacyDirectory {
		if record[12]&0x08 != 0 {
			base = []byte(strings.ToLower(string(base)))
		}
		if record[12]&0x10 != 0 {
			extension = []byte(strings.ToLower(string(extension)))
		}
	}
	if len(extension) != 0 {
		return string(base) + "." + string(extension), nil
	}
	return string(base), nil
}

func (v *Volume) validSFNRange(raw []byte, required bool) bool {
	end := len(raw)
	for end > 0 && raw[end-1] == ' ' {
		end--
	}
	if required && end == 0 {
		return false
	}
	for _, value := range raw[:end] {
		if value == ' ' {
			return false
		}
	}
	decoded, err := v.oem.Decode(raw[:end])
	if err != nil {
		return false
	}
	for _, value := range string(decoded) {
		if unicode.ToUpper(value) != value || value < 0x80 && !validSFNASCII(byte(value)) {
			return false
		}
	}
	return true
}

func (v *Volume) validSFNName(record []byte) bool {
	if record[0] == 0 || record[0] == 0xe5 || record[0] == ' ' {
		return false
	}
	if record[0] == '.' {
		return dotName(record, 1) || dotName(record, 2)
	}
	name := append([]byte(nil), record[:11]...)
	if name[0] == 0x05 {
		name[0] = 0xe5
	}
	return v.validSFNRange(name[:8], true) && v.validSFNRange(name[8:], false)
}

func bytesTrimRightSpace(value []byte) []byte {
	for len(value) != 0 && value[len(value)-1] == ' ' {
		value = value[:len(value)-1]
	}
	return value
}

func lfnUnits(record []byte) []uint16 {
	offsets := [...]int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
	result := make([]uint16, 0, len(offsets))
	for _, offset := range offsets {
		result = append(result, binary.LittleEndian.Uint16(record[offset:offset+2]))
	}
	return result
}

func decodeLFN(slots [][]uint16) (string, bool) {
	units := make([]uint16, 0, len(slots)*13)
	ended := false
	for _, slot := range slots {
		for _, unit := range slot {
			if ended {
				if unit != 0xffff {
					return "", false
				}
				continue
			}
			if unit == 0 {
				ended = true
				continue
			}
			if unit == 0xffff {
				ended = true
				continue
			}
			units = append(units, unit)
		}
	}
	if len(units) == 0 || len(units) > 255 {
		return "", false
	}
	runes := utf16.Decode(units)
	for _, value := range runes {
		if value == '\ufffd' || value == 0 || value == '/' || value == '\\' {
			return "", false
		}
	}
	return string(runes), true
}

func decodeFATTime(date, clock uint16, tenth byte) time.Time {
	if date == 0 {
		return time.Time{}
	}
	day, month, year := uint8(date&31), uint8((date>>5)&15), int64(date>>9)+1980
	hour, minute := uint8(clock>>11), uint8((clock>>5)&63)
	second := uint8(clock&31)*2 + tenth/100
	if hour > 23 || minute > 59 || second > 59 || tenth > 199 {
		return time.Time{}
	}
	calendarDate, err := calendar.New(calendar.Gregorian, calendar.AnnoDomini, year, month, day)
	if err != nil {
		return time.Time{}
	}
	ticks, err := (civil.Time{
		Date: calendarDate, Hours: hour, Minutes: minute, Seconds: second,
		Dus: uint32(tenth%100) * 100_000, Scale: civil.ScaleUTC(0),
	}).Ticks()
	if err != nil {
		return time.Time{}
	}
	utc, err := timescale.ToTime(ticks)
	if err != nil {
		return time.Time{}
	}
	return utc
}

func (v *Volume) readDirectory(dir directory) ([]entry, error) {
	return v.readDirectoryRecords(dir, false, false)
}

// readDirectoryForCheck can reserve the first two records of a non-root
// directory for the checker's independent validation of . and ... Normal
// filesystem access deliberately uses readDirectory so corrupt dot records
// are not made invisible while mounting.
func (v *Volume) readDirectoryForCheck(dir directory, skipDots bool) ([]entry, error) {
	return v.readDirectoryRecords(dir, skipDots, true)
}

func (v *Volume) readDirectoryRecords(dir directory, skipDots bool, tolerateMetadata bool) ([]entry, error) {
	data, err := v.directoryData(dir)
	if err != nil {
		return nil, err
	}
	result := make([]entry, 0)
	var slots [][]uint16
	expected := 0
	var checksum byte
	lfnStart := -1
	for offset := 0; offset+32 <= len(data); offset += 32 {
		record := data[offset : offset+32]
		if record[0] == 0 {
			break
		}
		if record[0] == 0xe5 {
			slots, expected, lfnStart = nil, 0, -1
			continue
		}
		if skipDots && offset < 64 {
			slots, expected, lfnStart = nil, 0, -1
			continue
		}
		if record[11] == 0x0f {
			ordinal := int(record[0] & 0x1f)
			if record[0]&0x40 != 0 {
				if ordinal == 0 || ordinal > 20 {
					slots, expected, lfnStart = nil, 0, -1
					continue
				}
				slots = make([][]uint16, ordinal)
				expected, checksum = ordinal, record[13]
				lfnStart = offset
			}
			if expected == 0 || ordinal != expected || record[12] != 0 || binary.LittleEndian.Uint16(record[26:28]) != 0 || record[13] != checksum {
				slots, expected, lfnStart = nil, 0, -1
				continue
			}
			slots[ordinal-1] = lfnUnits(record)
			expected--
			continue
		}
		if record[11]&0x08 != 0 {
			slots, expected, lfnStart = nil, 0, -1
			continue
		}
		if !tolerateMetadata && !v.validSFNName(record) {
			slots, expected, lfnStart = nil, 0, -1
			continue
		}
		shortName, err := v.decodeSFN(record)
		if err != nil {
			slots, expected, lfnStart = nil, 0, -1
			continue
		}
		name := shortName
		recordStart := offset
		if expected == 0 && len(slots) != 0 && lfnStart >= 0 && sfnChecksum(record[:11]) == checksum {
			if longName, ok := decodeLFN(slots); ok {
				name = longName
				recordStart = lfnStart
			}
		}
		slots, expected, lfnStart = nil, 0, -1
		if name == "." || name == ".." || name == "" {
			continue
		}
		cluster := uint32(binary.LittleEndian.Uint16(record[26:28]))
		if v.kind == fat32 {
			cluster |= uint32(binary.LittleEndian.Uint16(record[20:22])&0x0fff) << 16
		} else if !v.legacyDirectory && !tolerateMetadata && binary.LittleEndian.Uint16(record[20:22]) != 0 {
			continue
		}
		item := entry{
			name: name, cluster: cluster, size: binary.LittleEndian.Uint32(record[28:32]),
			attrs: record[11], shortName: shortName,
			modTime: decodeFATTime(binary.LittleEndian.Uint16(record[24:26]), binary.LittleEndian.Uint16(record[22:24]), 0),
			parent:  dir, recordStart: uint64(recordStart), recordOffset: uint64(offset),
		}
		if !v.legacyDirectory {
			item.createTime = decodeFATTime(binary.LittleEndian.Uint16(record[16:18]), binary.LittleEndian.Uint16(record[14:16]), record[13])
			item.accessTime = decodeFATTime(binary.LittleEndian.Uint16(record[18:20]), 0, 0)
		}
		copy(item.shortRaw[:], record[:11])
		if item.directory() {
			if item.cluster < 2 || item.cluster >= v.maxCluster {
				if tolerateMetadata {
					return nil, diskfs.ErrCorrupt
				}
				continue
			}
			if !tolerateMetadata && item.size != 0 {
				continue
			}
		} else {
			if !tolerateMetadata && (item.size == 0) != (item.cluster == 0) {
				continue
			}
			if item.cluster != 0 && (item.cluster < 2 || item.cluster >= v.maxCluster) {
				if tolerateMetadata {
					return nil, diskfs.ErrCorrupt
				}
				continue
			}
		}
		if !v.legacyDirectory && !tolerateMetadata && !validFATDateTime(binary.LittleEndian.Uint16(record[24:26]), binary.LittleEndian.Uint16(record[22:24])) {
			continue
		}
		result = append(result, item)
	}
	return result, nil
}

func splitPath(path string) ([]string, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return nil, nil
	}
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fs.ErrInvalid
		}
	}
	return parts, nil
}

func (v *Volume) find(path string) (entry, directory, bool, error) {
	return v.findEntry(path)
}

func (v *Volume) findEntry(path string) (entry, directory, bool, error) {
	parts, err := splitPath(path)
	if err != nil {
		return entry{}, directory{}, false, err
	}
	dir := v.rootDirectory()
	if len(parts) == 0 {
		return entry{name: "/", attrs: 0x10, cluster: dir.cluster}, dir, true, nil
	}
	for index, component := range parts {
		entries, err := v.readDirectory(dir)
		if err != nil {
			return entry{}, directory{}, false, err
		}
		found := false
		var item entry
		for _, candidate := range entries {
			if strings.EqualFold(candidate.name, component) || strings.EqualFold(candidate.shortName, component) {
				if found {
					return entry{}, directory{}, false, diskfs.ErrCorrupt
				}
				item, found = candidate, true
			}
		}
		if !found {
			return entry{}, directory{}, false, fs.ErrNotExist
		}

		if index+1 == len(parts) {
			return item, directory{cluster: item.cluster}, false, nil
		}
		if !item.directory() {
			return entry{}, directory{}, false, fs.ErrInvalid
		}
		dir = directory{cluster: item.cluster}
	}
	panic("unreachable")
}

func (v *Volume) findParent(path string) (directory, []string, string, error) {
	parts, err := splitPath(path)
	if err != nil {
		return directory{}, nil, "", err
	}
	if len(parts) == 0 {
		return directory{}, nil, "", fs.ErrInvalid
	}
	dir := v.rootDirectory()
	for _, component := range parts[:len(parts)-1] {
		entries, err := v.readDirectory(dir)
		if err != nil {
			return directory{}, nil, "", err
		}
		found := false
		var item entry
		for _, candidate := range entries {
			if strings.EqualFold(candidate.name, component) || strings.EqualFold(candidate.shortName, component) {
				if found {
					return directory{}, nil, "", diskfs.ErrCorrupt
				}
				item, found = candidate, true
			}
		}
		if !found {
			return directory{}, nil, "", fs.ErrNotExist
		}
		if !item.directory() {
			return directory{}, nil, "", fs.ErrInvalid
		}
		dir = directory{cluster: item.cluster}
	}
	return dir, parts, parts[len(parts)-1], nil
}

func (v *Volume) info(item entry, root bool) diskfs.Info {
	attributes := diskfs.FileAttributes(item.attrs) & diskfs.AttributeMask
	if root || item.directory() {
		mode := fs.FileMode(0o555)
		if !v.readOnly && attributes&diskfs.AttributeReadOnly == 0 {
			mode = 0o777
		}
		return diskfs.Info{Name: item.name, Type: diskfs.TypeDirectory, Mode: fs.ModeDir | mode, Attributes: attributes,
			CreateTime: item.createTime, ModTime: item.modTime, AccessTime: item.accessTime, FATStartCluster: item.cluster}
	}
	mode := fs.FileMode(0o444)
	if !v.readOnly && attributes&diskfs.AttributeReadOnly == 0 {
		mode = 0o666
	}
	return diskfs.Info{Name: item.name, Type: diskfs.TypeRegular | diskfs.TypeSeekable, Mode: mode, Size: uint64(item.size),
		Attributes: attributes, CreateTime: item.createTime, ModTime: item.modTime, AccessTime: item.accessTime, FATStartCluster: item.cluster}
}

func clustersForSize(size, clusterSize uint64) uint64 {
	if size == 0 {
		return 0
	}
	return 1 + (size-1)/clusterSize
}

func (v *Volume) rollbackAllocatedClusters(clusters []uint32, restoreFSInfo bool, oldFree, oldNext uint32, oldKnown bool) error {
	var rollbackErr error
	for _, cluster := range clusters {
		if err := v.setFATValue(cluster, 0); err != nil && rollbackErr == nil {
			rollbackErr = err
		}
	}
	if restoreFSInfo && v.kind == fat32 && v.fsInfoSector != 0 {
		var err error
		if oldKnown {
			err = v.writeFSInfo(oldFree, oldNext)
			if err == nil {
				v.freeCount, v.nextFree, v.fsInfoKnown = oldFree, oldNext, true
			}
		} else {
			err = v.invalidateFSInfo()
		}
		if err != nil && rollbackErr == nil {
			rollbackErr = err
		}
	}
	if err := v.syncBacking(); err != nil {
		rollbackErr = err
	}
	return rollbackErr
}

func (v *Volume) allocateClusters(count uint64) ([]uint32, error) {
	clusters, err := v.findFreeClusters(count)
	if err != nil {
		return nil, err
	}
	if err := v.claimClusters(clusters, true); err != nil {
		return nil, err
	}
	return clusters, nil
}

func (v *Volume) findFreeClusters(count uint64) ([]uint32, error) {
	if count == 0 {
		return nil, nil
	}
	if count > uint64(v.maxCluster-2) {
		return nil, diskfs.ErrNoSpace
	}
	clusters := make([]uint32, 0, min(count, 4096))
	start := uint32(2)
	if v.kind == fat32 && v.fsInfoKnown && v.nextFree >= 2 && v.nextFree < v.maxCluster {
		start = v.nextFree
	}
	for _, bounds := range [][2]uint32{{start, v.maxCluster}, {2, start}} {
		for cluster := bounds[0]; cluster < bounds[1] && uint64(len(clusters)) < count; cluster++ {
			if v.reservedClusters[cluster] {
				continue
			}
			value, err := v.fatValue(cluster)
			if err != nil {
				return nil, err
			}
			if value == 0 {
				clusters = append(clusters, cluster)
			}
		}
	}
	if uint64(len(clusters)) != count {
		return nil, diskfs.ErrNoSpace
	}
	return clusters, nil
}

func (v *Volume) claimClusters(clusters []uint32, initialize bool) error {
	if len(clusters) == 0 {
		return nil
	}
	if v.undeleteFAT {
		if err := v.finishNextorUndelete(); err != nil {
			return err
		}
	}
	oldFree, oldNext, oldKnown := v.freeCount, v.nextFree, v.fsInfoKnown
	allocated := 0
	for index, cluster := range clusters {
		next := v.endOfChainValue()
		if index+1 < len(clusters) {
			next = clusters[index+1]
		}
		if err := v.setFATValue(cluster, next); err != nil {
			if rollbackErr := v.rollbackAllocatedClusters(clusters[:allocated+1], false, 0, 0, false); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		allocated++
	}
	if initialize {
		zeroes := make([]byte, v.clusterSize)
		for _, cluster := range clusters {
			if err := v.write(v.clusterOffset(cluster), zeroes); err != nil {
				if rollbackErr := v.rollbackAllocatedClusters(clusters, false, 0, 0, false); rollbackErr != nil {
					return rollbackErr
				}
				return err
			}
		}
	}
	if v.kind == fat32 && v.fsInfoSector != 0 {
		if !v.fsInfoKnown || uint64(v.freeCount) < uint64(len(clusters)) {
			free, next, err := v.scanFreeClusters()
			if err != nil {
				if rollbackErr := v.rollbackAllocatedClusters(clusters, false, 0, 0, false); rollbackErr != nil {
					return rollbackErr
				}
				return err
			}
			v.freeCount, v.nextFree, v.fsInfoKnown = free+uint32(len(clusters)), next, true
		}
		free := v.freeCount - uint32(len(clusters))
		next, err := v.findNextFree(clusters[len(clusters)-1] + 1)
		if err == nil {
			err = v.writeFSInfo(free, next)
		}
		if err == nil {
			v.freeCount, v.nextFree = free, next
		} else {
			v.fsInfoKnown = false
		}
		if err != nil {
			if rollbackErr := v.rollbackAllocatedClusters(clusters, true, oldFree, oldNext, oldKnown); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
	}
	return nil
}

// finishNextorUndelete releases the snapshot before an allocation can reuse
// deleted clusters. Flush its replacement before publishing the clean flag.
func (v *Volume) finishNextorUndelete() error {
	sector := make([]byte, v.sectorSize)
	primary := uint64(v.reserved) * uint64(v.sectorSize)
	length := uint64(v.fatSectors) * uint64(v.sectorSize)
	mirror := primary + uint64(v.fatCopies-1)*length
	for offset := uint64(0); offset < length; offset += uint64(v.sectorSize) {
		if err := v.read(primary+offset, sector); err != nil {
			return err
		}
		if err := v.write(mirror+offset, sector); err != nil {
			return err
		}
	}
	if err := v.syncBacking(); err != nil {
		return err
	}
	if err := v.write(nextorDirtyFlagOffset, []byte{0}); err != nil {
		return err
	}
	v.undeleteFAT = false
	return v.syncBacking()
}

func (v *Volume) freeClusters(clusters []uint32) error {
	var firstErr error
	for _, cluster := range clusters {
		if err := v.setFATValue(cluster, 0); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(clusters) != 0 && v.kind == fat32 && v.fsInfoSector != 0 {
		if firstErr != nil || !v.fsInfoKnown {
			if err := v.invalidateFSInfo(); err != nil && firstErr == nil {
				firstErr = err
			}
		} else {
			free := v.freeCount + uint32(len(clusters))
			if free > v.maxCluster-2 {
				firstErr = diskfs.ErrCorrupt
				_ = v.invalidateFSInfo()
			} else {
				next := v.nextFree
				for _, cluster := range clusters {
					if next == sn.MaxUint32 || cluster < next {
						next = cluster
					}
				}
				if err := v.writeFSInfo(free, next); err != nil {
					firstErr = err
					_ = v.invalidateFSInfo()
				} else {
					v.freeCount, v.nextFree = free, next
				}
			}
		}
	}
	return firstErr
}

func (v *Volume) restoreClusterChain(clusters []uint32) error {
	var firstErr error
	for index, cluster := range clusters {
		next := v.endOfChainValue()
		if index+1 < len(clusters) {
			next = clusters[index+1]
		}
		if err := v.setFATValue(cluster, next); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(clusters) != 0 && v.kind == fat32 && v.fsInfoSector != 0 {
		if err := v.invalidateFSInfo(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (v *Volume) zeroFileRange(chain []uint32, start, end uint64) error {
	if start >= end {
		return nil
	}
	zeroes := make([]byte, v.clusterSize)
	position := start
	for position < end {
		chainIndex := position / v.clusterSize
		within := position % v.clusterSize
		chunk := v.clusterSize - within
		if end-position < chunk {
			chunk = end - position
		}
		if chainIndex >= uint64(len(chain)) {
			return diskfs.ErrCorrupt
		}
		if err := v.write(v.clusterOffset(chain[chainIndex])+within, zeroes[:chunk]); err != nil {
			return err
		}
		position += chunk
	}
	return nil
}

func (v *Volume) updateEntrySize(item entry, cluster uint32, size uint32) error {
	data, err := v.directoryData(item.parent)
	if err != nil {
		return err
	}
	if item.recordOffset > uint64(len(data)) || 32 > uint64(len(data))-item.recordOffset {
		return diskfs.ErrCorrupt
	}
	record := append([]byte(nil), data[item.recordOffset:item.recordOffset+32]...)
	if record[0] == 0 || record[0] == 0xe5 || record[11] == 0x0f {
		return diskfs.ErrCorrupt
	}
	v.setRecordCluster(record, cluster)
	binary.LittleEndian.PutUint32(record[28:32], size)
	if !item.directory() {
		record[11] |= byte(diskfs.AttributeArchive)
	}
	date, clock, _ := fatTimestamp(v.now())
	if !v.legacyDirectory {
		binary.LittleEndian.PutUint16(record[18:20], date)
	}
	binary.LittleEndian.PutUint16(record[22:24], clock)
	binary.LittleEndian.PutUint16(record[24:26], date)
	return v.writeDirectoryAt(item.parent, item.recordOffset, record)
}

func (v *Volume) touchEntry(item entry, archive bool) error {
	record, err := v.rawRecord(item)
	if err != nil {
		return err
	}
	if record[0] == 0 || record[0] == 0xe5 || record[11] == 0x0f {
		return diskfs.ErrCorrupt
	}
	if archive && !item.directory() {
		record[11] |= byte(diskfs.AttributeArchive)
	}
	v.setRecordCluster(record, item.cluster)
	date, clock, _ := fatTimestamp(v.now())
	if !v.legacyDirectory {
		binary.LittleEndian.PutUint16(record[18:20], date)
	}
	binary.LittleEndian.PutUint16(record[22:24], clock)
	binary.LittleEndian.PutUint16(record[24:26], date)
	return v.writeDirectoryAt(item.parent, item.recordOffset, record)
}

func (v *Volume) resizeFile(item *entry, chain *[]uint32, size uint64) error {
	if size > sn.MaxUint32 {
		return fs.ErrInvalid
	}
	oldSize := uint64(item.size)
	if size == oldSize {
		return nil
	}
	oldChain := *chain
	wanted := clustersForSize(size, v.clusterSize)
	current := uint64(len(oldChain))
	if current < clustersForSize(oldSize, v.clusterSize) {
		return diskfs.ErrCorrupt
	}
	newChain := append([]uint32(nil), oldChain...)
	startCluster := item.cluster

	switch {
	case wanted > current:
		original, err := v.rawRecord(*item)
		if err != nil {
			return err
		}
		added, err := v.allocateClusters(wanted - current)
		if err != nil {
			return err
		}
		rollback := func() error {
			var rollbackErr error
			if current != 0 {
				if err := v.restoreClusterChain(oldChain); err != nil {
					rollbackErr = err
				}
			}
			if err := v.freeClusters(added); err != nil {
				rollbackErr = err
			}
			if err := v.writeDirectoryAt(item.parent, item.recordOffset, original); err != nil {
				rollbackErr = err
			}
			if err := v.syncBacking(); err != nil {
				rollbackErr = err
			}
			return rollbackErr
		}
		if current != 0 {
			if err := v.setFATValue(oldChain[current-1], added[0]); err != nil {
				if rollbackErr := rollback(); rollbackErr != nil {
					return rollbackErr
				}
				return err
			}
		} else {
			startCluster = added[0]
		}
		newChain = append(newChain, added...)
		zeroEnd := size
		if existingEnd := current * v.clusterSize; zeroEnd > existingEnd {
			zeroEnd = existingEnd
		}
		if err := v.zeroFileRange(oldChain, oldSize, zeroEnd); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if err := v.syncBacking(); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if err := v.updateEntrySize(*item, startCluster, uint32(size)); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if err := v.syncBacking(); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
	case wanted < current:
		original, err := v.rawRecord(*item)
		if err != nil {
			return err
		}
		var zeroedOffset uint64
		var zeroedData []byte
		if wanted != 0 && size%v.clusterSize != 0 {
			zeroedOffset = v.clusterOffset(oldChain[wanted-1]) + size%v.clusterSize
			oldEnd := oldSize
			clusterEnd := wanted * v.clusterSize
			if oldEnd > clusterEnd {
				oldEnd = clusterEnd
			}
			if oldEnd > size {
				zeroedData = make([]byte, oldEnd-size)
				if err := v.read(zeroedOffset, zeroedData); err != nil {
					return err
				}
			}
			if err := v.zeroFileRange(oldChain[:wanted], size, wanted*v.clusterSize); err != nil {
				return err
			}
		}
		rollback := func() error {
			var rollbackErr error
			if err := v.restoreClusterChain(oldChain); err != nil {
				rollbackErr = err
			}
			if zeroedData != nil {
				if err := v.write(zeroedOffset, zeroedData); err != nil {
					rollbackErr = err
				}
			}
			if err := v.writeDirectoryAt(item.parent, item.recordOffset, original); err != nil {
				rollbackErr = err
			}
			if err := v.syncBacking(); err != nil {
				rollbackErr = err
			}
			return rollbackErr
		}
		if wanted == 0 {
			startCluster = 0
		}
		if err := v.updateEntrySize(*item, startCluster, uint32(size)); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if err := v.syncBacking(); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if wanted != 0 {
			if err := v.setFATValue(oldChain[wanted-1], v.endOfChainValue()); err != nil {
				if rollbackErr := rollback(); rollbackErr != nil {
					return rollbackErr
				}
				return err
			}
		}
		if err := v.freeClusters(oldChain[wanted:]); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		if err := v.syncBacking(); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		newChain = newChain[:wanted]
	case size > oldSize:
		if err := v.zeroFileRange(newChain, oldSize, size); err != nil {
			return err
		}
		if err := v.updateEntrySize(*item, startCluster, uint32(size)); err != nil {
			return err
		}
	case size < oldSize:
		if err := v.zeroFileRange(newChain, size, current*v.clusterSize); err != nil {
			return err
		}
		if err := v.updateEntrySize(*item, startCluster, uint32(size)); err != nil {
			return err
		}
	}

	item.cluster = startCluster
	item.size = uint32(size)
	*chain = newChain
	return nil
}

// CaseFoldPaths describes the case comparison used by FAT directory lookup.
func (*Volume) CaseFoldPaths() bool { return true }

// LookupPathNames returns the VFAT and short names from the same directory
// records used for normal FAT path lookup.

func (v *Volume) Stat(_ context.Context, path string) (diskfs.Info, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return diskfs.Info{}, fs.ErrClosed
	}
	item, _, root, err := v.find(path)
	if err != nil {
		return diskfs.Info{}, err
	}
	return v.info(item, root), nil
}

// ReadDir implements diskfs.Directory.
func (v *Volume) ReadDir(_ context.Context, path string) ([]diskfs.DirEntry, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, fs.ErrClosed
	}
	item, dir, root, err := v.find(path)
	if err != nil {
		return nil, err
	}
	if !root && !item.directory() {
		return nil, fs.ErrInvalid
	}
	entries, err := v.readDirectory(dir)
	if err != nil {
		return nil, err
	}
	result := make([]diskfs.DirEntry, 0, len(entries))
	for _, child := range entries {
		result = append(result, diskfs.DirEntry{Name: child.name, Info: v.info(child, false)})
	}
	return result, nil
}

// ReadNativeDOSDir returns canonical entries and their authoritative SFNs
// from the same locked FAT directory scan, avoiding an N+1 lookup race.
func (v *Volume) ReadNativeDOSDir(_ context.Context, path string) (diskfs.NativeDOSDirectory, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return diskfs.NativeDOSDirectory{}, fs.ErrClosed
	}
	item, dir, root, err := v.find(path)
	if err != nil {
		return diskfs.NativeDOSDirectory{}, err
	}
	if !root && !item.directory() {
		return diskfs.NativeDOSDirectory{}, fs.ErrInvalid
	}
	entries, err := v.readDirectory(dir)
	if err != nil {
		return diskfs.NativeDOSDirectory{}, err
	}
	result := diskfs.NativeDOSDirectory{
		OEMCodepage: v.oem.Codepage(),
		Entries:     make([]diskfs.NativeDOSDirEntry, 0, len(entries)),
	}
	for _, child := range entries {
		result.Entries = append(result.Entries, diskfs.NativeDOSDirEntry{
			Entry:     diskfs.DirEntry{Name: child.name, Info: v.info(child, false)},
			ShortName: child.shortRaw,
		})
	}
	return result, nil
}

// Open implements diskfs.Directory.
func (v *Volume) Open(_ context.Context, path string, options diskfs.OpenOptions) (diskfs.Handle, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, fs.ErrClosed
	}
	if options.Flags&(diskfs.OpenRead|diskfs.OpenWrite) == 0 {
		return nil, diskfs.ErrInvalidArgument
	}
	mutating := options.Flags.Writable() || options.Flags&(diskfs.OpenCreate|diskfs.OpenTruncate|diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0
	if mutating && v.readOnly {
		return nil, diskfs.ErrWriteProtected
	}
	if options.Flags&diskfs.OpenTruncate != 0 && !options.Flags.Writable() {
		return nil, fs.ErrPermission
	}
	item, dir, root, err := v.find(path)
	created := false
	if errors.Is(err, fs.ErrNotExist) && options.Flags&diskfs.OpenCreate != 0 {
		parent, _, leaf, parentErr := v.findParent(path)
		if parentErr != nil {
			return nil, parentErr
		}
		if err := v.requireExclusiveDirectory(parent); err != nil {
			return nil, err
		}
		item, _, err = v.createFile(parent, leaf, [11]byte{})
		if err != nil {
			return nil, err
		}
		dir, root, created = directory{cluster: item.cluster}, false, true
	} else if err != nil {
		return nil, err
	}
	if !created && mutating && item.attrs&byte(diskfs.AttributeReadOnly) != 0 {
		return nil, fs.ErrPermission
	}
	if !created && options.Flags&(diskfs.OpenCreate|diskfs.OpenExclusive) == diskfs.OpenCreate|diskfs.OpenExclusive {
		return nil, fs.ErrExist
	}
	if root || item.directory() {
		if mutating {
			return nil, fs.ErrInvalid
		}
		if options.Flags&diskfs.OpenDirectory == 0 {
			return nil, fs.ErrInvalid
		}
		entries, err := v.readDirectory(dir)
		if err != nil {
			return nil, err
		}
		var data []byte
		for _, child := range entries {
			data = append(data, child.name...)
			data = append(data, '\r')
		}
		return &memoryHandle{data: data, info: v.info(item, root)}, nil
	}
	chain, err := v.exactFileChain(item)
	if err != nil {
		return nil, err
	}
	if mutating {
		if err := v.requireExclusiveChain(chain); err != nil {
			return nil, err
		}
		if err := v.requireExclusiveDirectory(item.parent); err != nil {
			return nil, err
		}
	}
	handle := &fileHandle{
		volume: v, item: item, chain: chain,
		readable: options.Flags&diskfs.OpenRead != 0, writable: options.Flags.Writable(),
		alwaysAppend: options.Flags&(diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0,
	}
	if options.Flags&diskfs.OpenTruncate != 0 {
		if err := v.resizeFile(&handle.item, &handle.chain, 0); err != nil {
			return nil, err
		}
	}
	if !v.readOnly {
		if v.openFiles == nil {
			v.openFiles = make(map[fileRecord]int)
		}
		v.openFiles[recordOf(item)]++
	}
	return handle, nil
}

func (v *Volume) mutationError() error {
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	return diskfs.ErrNotSupported
}

func (v *Volume) setRecordCluster(record []byte, cluster uint32) {
	binary.LittleEndian.PutUint16(record[26:28], uint16(cluster))
	if v.kind == fat32 {
		binary.LittleEndian.PutUint16(record[20:22], uint16(cluster>>16)&0x0fff)
	} else if !v.legacyDirectory {
		binary.LittleEndian.PutUint16(record[20:22], 0)
	}
}

func (v *Volume) dotRecord(dots int, cluster uint32, now time.Time) []byte {
	record := make([]byte, 32)
	for index := 0; index < 11; index++ {
		record[index] = ' '
	}
	for index := 0; index < dots; index++ {
		record[index] = '.'
	}
	record[11] = 0x10
	date, clock, tenth := fatTimestamp(now)
	if !v.legacyDirectory {
		record[13] = tenth
		binary.LittleEndian.PutUint16(record[14:16], clock)
		binary.LittleEndian.PutUint16(record[16:18], date)
		binary.LittleEndian.PutUint16(record[18:20], date)
	}
	binary.LittleEndian.PutUint16(record[22:24], clock)
	binary.LittleEndian.PutUint16(record[24:26], date)
	v.setRecordCluster(record, cluster)
	return record
}

// Mkdir implements diskfs.Directory.
func (v *Volume) Mkdir(ctx context.Context, path string, _ fs.FileMode) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return fs.ErrClosed
	}
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	if _, _, _, err := v.find(path); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent, _, leaf, err := v.findParent(path)
	if err != nil {
		return err
	}
	if err := v.requireExclusiveDirectory(parent); err != nil {
		return err
	}
	var clusters []uint32
	rollbackCluster := func(original error) error {
		if len(clusters) == 0 {
			return original
		}
		rollbackErr := v.freeClusters(clusters)
		if syncErr := v.syncBacking(); syncErr != nil {
			rollbackErr = syncErr
		}
		if rollbackErr != nil {
			return rollbackErr
		}
		return original
	}
	// Reserve the parent entry before allocating a cluster for the child.
	// A full fixed root must fail even when there are no clusters left.
	initialize := func() (uint32, error) {
		var err error
		clusters, err = v.allocateClusters(1)
		if err != nil {
			return 0, err
		}
		cluster := clusters[0]
		parentCluster := parent.cluster
		if parent.fixed || v.kind == fat32 && parent.cluster == v.rootCluster {
			parentCluster = 0
		}
		now := v.now()
		data := make([]byte, v.clusterSize)
		copy(data[:32], v.dotRecord(1, cluster, now))
		copy(data[32:64], v.dotRecord(2, parentCluster, now))
		if err := v.write(v.clusterOffset(cluster), data); err != nil {
			return 0, err
		}
		return cluster, v.syncBacking()
	}
	item, _, _, err := v.createNodePreferred(parent, leaf, 0x10, 0, 0, nil, nil, nil, [11]byte{}, initialize)
	if err != nil {
		return rollbackCluster(err)
	}
	if err := v.syncBacking(); err != nil {
		if _, deleteErr := v.markEntryDeleted(item); deleteErr != nil {
			return deleteErr
		}
		return rollbackCluster(err)
	}
	return nil
}

func (v *Volume) markEntryDeleted(item entry) ([]byte, error) {
	data, err := v.directoryData(item.parent)
	if err != nil {
		return nil, err
	}
	if item.recordStart > item.recordOffset || item.recordOffset+32 > uint64(len(data)) {
		return nil, diskfs.ErrCorrupt
	}
	original := append([]byte(nil), data[item.recordStart:item.recordOffset+32]...)
	deleted := append([]byte(nil), original...)
	for offset := 0; offset < len(deleted); offset += 32 {
		deleted[offset] = 0xe5
	}
	if err := v.writeDirectoryAt(item.parent, item.recordStart, deleted); err != nil {
		rollbackErr := v.writeDirectoryAt(item.parent, item.recordStart, original)
		if syncErr := v.syncBacking(); syncErr != nil {
			rollbackErr = syncErr
		}
		if rollbackErr != nil {
			return nil, rollbackErr
		}
		return nil, err
	}
	return original, nil
}

func (v *Volume) restoreEntry(item entry, original []byte) error {
	expected := item.recordOffset - item.recordStart + 32
	if uint64(len(original)) != expected {
		return diskfs.ErrCorrupt
	}
	return v.writeDirectoryAt(item.parent, item.recordStart, original)
}

func (v *Volume) deleteEntry(item entry, chain []uint32) error {
	original, err := v.markEntryDeleted(item)
	if err != nil {
		return err
	}
	rollback := func(restoreChain bool) error {
		var rollbackErr error
		if restoreChain {
			if err := v.restoreClusterChain(chain); err != nil {
				rollbackErr = err
			}
		}
		if err := v.restoreEntry(item, original); err != nil {
			rollbackErr = err
		}
		if err := v.syncBacking(); err != nil {
			rollbackErr = err
		}
		return rollbackErr
	}
	if err := v.syncBacking(); err != nil {
		if rollbackErr := rollback(false); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	if err := v.freeClusters(chain); err != nil {
		if rollbackErr := rollback(true); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	if err := v.syncBacking(); err != nil {
		if rollbackErr := rollback(true); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	return nil
}

// Remove implements diskfs.Directory.
func (v *Volume) Remove(ctx context.Context, path string, directoryExpected bool) error {
	return v.remove(ctx, path, directoryExpected, nil)
}

func (v *Volume) RemoveOpen(ctx context.Context, path string, handle diskfs.Handle) error {
	retained, ok := handle.(*fileHandle)
	if !ok || retained == nil {
		return diskfs.ErrInvalidArgument
	}
	return v.remove(ctx, path, false, retained)
}

func (v *Volume) remove(ctx context.Context, path string, directoryExpected bool, retained *fileHandle) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.closed {
		return fs.ErrClosed
	}
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	item, dir, root, err := v.find(path)
	if err != nil {
		return err
	}
	if root || item.directory() != directoryExpected {
		return fs.ErrInvalid
	}
	if item.attrs&byte(diskfs.AttributeReadOnly) != 0 {
		return fs.ErrPermission
	}
	if err := v.requireExclusiveDirectory(item.parent); err != nil {
		return err
	}
	if item.directory() {
		entries, err := v.readDirectory(dir)
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return diskfs.ErrNotEmpty
		}
	}
	var chain []uint32
	if item.cluster != 0 {
		chain, err = v.chain(item.cluster)
		if err != nil {
			return err
		}
	}
	if err := v.requireExclusiveChain(chain); err != nil {
		return err
	}
	if err := v.checkNamespaceOpen(item, retained); err != nil {
		return err
	}
	if err := v.deleteEntry(item, chain); err != nil {
		return err
	}
	if retained != nil {
		delete(v.openFiles, recordOf(item))
		retained.closed = true
	}
	return nil
}

func sameDirectory(first, second directory) bool {
	return first.fixed == second.fixed && first.cluster == second.cluster
}

func (v *Volume) rawRecord(item entry) ([]byte, error) {
	data, err := v.directoryData(item.parent)
	if err != nil {
		return nil, err
	}
	if item.recordOffset+32 > uint64(len(data)) {
		return nil, diskfs.ErrCorrupt
	}
	return append([]byte(nil), data[item.recordOffset:item.recordOffset+32]...), nil
}

func (v *Volume) parentContainsCluster(path string, target uint32) (bool, error) {
	parts, err := splitPath(path)
	if err != nil {
		return false, err
	}
	dir := v.rootDirectory()
	for _, component := range parts[:len(parts)-1] {
		if !dir.fixed && dir.cluster == target {
			return true, nil
		}
		entries, err := v.readDirectory(dir)
		if err != nil {
			return false, err
		}
		found := false
		var item entry
		for _, candidate := range entries {
			if strings.EqualFold(candidate.name, component) || strings.EqualFold(candidate.shortName, component) {
				if found {
					return false, diskfs.ErrCorrupt
				}
				item, found = candidate, true
			}
		}
		if !found {
			return false, fs.ErrNotExist
		}
		if !item.directory() {
			return false, fs.ErrInvalid
		}
		dir = directory{cluster: item.cluster}
	}
	return !dir.fixed && dir.cluster == target, nil
}

func (v *Volume) changeParentDot(item entry, newParent directory) ([]byte, error) {
	dir := directory{cluster: item.cluster}
	data, err := v.directoryData(dir)
	if err != nil {
		return nil, err
	}
	if len(data) < 64 || data[0] != '.' || data[32] != '.' || data[33] != '.' || data[43] != 0x10 {
		return nil, diskfs.ErrCorrupt
	}
	original := append([]byte(nil), data[32:64]...)
	record := append([]byte(nil), original...)
	cluster := newParent.cluster
	if newParent.fixed || v.kind == fat32 && newParent.cluster == v.rootCluster {
		cluster = 0
	}
	v.setRecordCluster(record, cluster)
	if err := v.writeDirectoryAt(dir, 32, record); err != nil {
		return nil, err
	}
	return original, nil
}

// Rename implements diskfs.Directory.
func (v *Volume) Rename(ctx context.Context, oldPath, newPath string) error {
	return v.rename(ctx, oldPath, newPath, nil)
}

func (v *Volume) RenameOpen(ctx context.Context, oldPath, newPath string, handle diskfs.Handle) error {
	retained, ok := handle.(*fileHandle)
	if !ok || retained == nil {
		return diskfs.ErrInvalidArgument
	}
	return v.rename(ctx, oldPath, newPath, retained)
}

func (v *Volume) rename(ctx context.Context, oldPath, newPath string, retained *fileHandle) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.closed {
		return fs.ErrClosed
	}
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	item, _, root, err := v.find(oldPath)
	if err != nil {
		return err
	}
	if root {
		return fs.ErrInvalid
	}
	if item.directory() && item.attrs&byte(diskfs.AttributeReadOnly) != 0 {
		return fs.ErrPermission
	}
	if err := v.requireExclusiveDirectory(item.parent); err != nil {
		return err
	}
	if item.cluster != 0 {
		itemChain, chainErr := v.chain(item.cluster)
		if chainErr != nil {
			return chainErr
		}
		if err := v.requireExclusiveChain(itemChain); err != nil {
			return err
		}
	}
	if oldPath == newPath && retained == nil {
		return nil
	}
	if err := v.checkNamespaceOpen(item, retained); err != nil {
		return err
	}
	if oldPath == newPath {
		return nil
	}
	newParent, _, newName, err := v.findParent(newPath)
	if err != nil {
		return err
	}
	sameParent := sameDirectory(item.parent, newParent)
	if !sameParent {
		if err := v.requireExclusiveDirectory(newParent); err != nil {
			return err
		}
	}
	var target *entry
	var targetChain []uint32
	requested := [11]byte{}
	if existing, existingDir, existingRoot, findErr := v.find(newPath); findErr == nil {
		if existingRoot {
			return fs.ErrInvalid
		}
		if !sameEntry(item, existing) {
			// A DOS rename requires a free destination. An existing FAT alias
			// may be absent from the guest's view in another codepage.
			if retained != nil || requested != ([11]byte{}) {
				return fs.ErrExist
			}
			if v.openFiles[recordOf(existing)] != 0 {
				return diskfs.ErrBusy
			}
			if existing.attrs&byte(diskfs.AttributeReadOnly) != 0 {
				return fs.ErrPermission
			}
			if item.directory() != existing.directory() {
				return fs.ErrInvalid
			}
			if existing.directory() {
				children, readErr := v.readDirectory(existingDir)
				if readErr != nil {
					return readErr
				}
				if len(children) != 0 {
					return diskfs.ErrNotEmpty
				}
			}
			if existing.cluster != 0 {
				targetChain, err = v.chain(existing.cluster)
				if err != nil {
					return err
				}
				if err := v.requireExclusiveChain(targetChain); err != nil {
					return err
				}
			}
			target = &existing
		}
	} else if !errors.Is(findErr, fs.ErrNotExist) {
		return findErr
	}
	if item.directory() {
		inside, err := v.parentContainsCluster(newPath, item.cluster)
		if err != nil {
			return err
		}
		if inside {
			return fs.ErrInvalid
		}
	}
	template, err := v.rawRecord(item)
	if err != nil {
		return err
	}
	var ignored []entry
	if sameParent {
		ignored = append(ignored, item)
	}
	if target != nil {
		ignored = append(ignored, *target)
	}
	attrs := item.attrs
	if !item.directory() {
		attrs |= byte(diskfs.AttributeArchive)
	}
	var preferred *entry
	if sameParent {
		preferred = &item
	} else if requested == ([11]byte{}) && newName == item.name {
		// A move with the same leaf keeps the alias already stored on disk
		// when the destination directory permits it.
		requested = item.shortRaw
	}
	newItem, _, reusedSource, err := v.createNodePreferred(newParent, newName, attrs, item.cluster, item.size, template, ignored, preferred, requested, nil)
	if err != nil {
		return err
	}
	var oldDot []byte
	parentChanged := item.directory() && !sameParent
	type entryBackup struct {
		item     entry
		original []byte
	}
	rollback := func(backups []entryBackup) error {
		var rollbackErr error
		if _, err := v.markEntryDeleted(newItem); err != nil {
			rollbackErr = err
		}
		for index := len(backups) - 1; index >= 0; index-- {
			if err := v.restoreEntry(backups[index].item, backups[index].original); err != nil {
				rollbackErr = err
			}
		}
		if parentChanged && oldDot != nil {
			if err := v.writeDirectoryAt(directory{cluster: item.cluster}, 32, oldDot); err != nil {
				rollbackErr = err
			}
		}
		if err := v.syncBacking(); err != nil {
			rollbackErr = err
		}
		return rollbackErr
	}
	if parentChanged {
		oldDot, err = v.changeParentDot(item, newParent)
		if err != nil {
			if rollbackErr := rollback(nil); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
	}
	backups := make([]entryBackup, 0, 2)
	if reusedSource != nil {
		backups = append(backups, entryBackup{item: item, original: reusedSource})
	}
	if target != nil {
		original, deleteErr := v.markEntryDeleted(*target)
		if deleteErr != nil {
			if rollbackErr := rollback(nil); rollbackErr != nil {
				return rollbackErr
			}
			return deleteErr
		}
		backups = append(backups, entryBackup{item: *target, original: original})
	}
	if reusedSource == nil {
		original, err := v.markEntryDeleted(item)
		if err != nil {
			if rollbackErr := rollback(backups); rollbackErr != nil {
				return rollbackErr
			}
			return err
		}
		backups = append(backups, entryBackup{item: item, original: original})
	}
	if err := v.syncBacking(); err != nil {
		if rollbackErr := rollback(backups); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	if retained != nil {
		delete(v.openFiles, recordOf(item))
		v.openFiles[recordOf(newItem)] = 1
		retained.item = newItem
		return nil
	}
	if err := v.freeClusters(targetChain); err != nil {
		return err
	}
	return v.syncBacking()
}

func (v *Volume) checkNamespaceOpen(item entry, retained *fileHandle) error {
	count := v.openFiles[recordOf(item)]
	if retained == nil {
		if count != 0 {
			return diskfs.ErrBusy
		}
		return nil
	}
	if retained.closed || retained.volume != v || !sameEntry(item, retained.item) {
		return diskfs.ErrInvalidArgument
	}
	if count != 1 {
		return diskfs.ErrBusy
	}
	return nil
}

// SetAttr implements diskfs.Directory.
func (v *Volume) SetAttr(_ context.Context, path string, update diskfs.AttrUpdate) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return fs.ErrClosed
	}
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	item, _, root, err := v.find(path)
	if err != nil {
		return err
	}
	if root {
		return fs.ErrPermission
	}
	return v.setAttrLocked(item, update)
}

func (v *Volume) setAttrLocked(item entry, update diskfs.AttrUpdate) error {
	if update.UID != nil || update.GID != nil ||
		v.legacyDirectory && (update.CreateTime != nil || update.AccessTime != nil) {
		return diskfs.ErrNotSupported
	}
	metadata := update.Mode != nil || update.Attributes != nil || update.CreateTime != nil || update.AccessTime != nil || update.ModTime != nil
	if update.Size == nil && !metadata {
		return nil
	}
	if update.Size != nil && item.directory() {
		return fs.ErrInvalid
	}
	if err := v.requireExclusiveDirectory(item.parent); err != nil {
		return err
	}
	attributes := diskfs.FileAttributes(item.attrs) & diskfs.AttributeMask
	if update.Attributes != nil {
		if *update.Attributes&^diskfs.AttributeMask != 0 {
			return fs.ErrInvalid
		}
		attributes = *update.Attributes
	}
	if update.Mode != nil {
		if update.Mode.Perm()&0o222 == 0 {
			attributes |= diskfs.AttributeReadOnly
		} else {
			attributes &^= diskfs.AttributeReadOnly
		}
	}
	if update.Size != nil && item.attrs&byte(diskfs.AttributeReadOnly) != 0 && attributes&diskfs.AttributeReadOnly != 0 {
		return fs.ErrPermission
	}
	type encodedTime struct {
		date  uint16
		clock uint16
		tenth byte
	}
	encode := func(value *time.Time) (encodedTime, error) {
		if value == nil {
			return encodedTime{}, nil
		}
		date, clock, tenth, encodeErr := checkedFATTimestamp(*value)
		return encodedTime{date: date, clock: clock, tenth: tenth}, encodeErr
	}
	created, err := encode(update.CreateTime)
	if err != nil {
		return err
	}
	accessed, err := encode(update.AccessTime)
	if err != nil {
		return err
	}
	modified, err := encode(update.ModTime)
	if err != nil {
		return err
	}
	if update.Size != nil {
		chain, chainErr := v.exactFileChain(item)
		if chainErr != nil {
			return chainErr
		}
		if err := v.requireExclusiveChain(chain); err != nil {
			return err
		}
		if err := v.resizeFile(&item, &chain, *update.Size); err != nil {
			return err
		}
	}
	if metadata {
		record, err := v.rawRecord(item)
		if err != nil {
			return err
		}
		if update.Mode != nil || update.Attributes != nil {
			record[11] = record[11]&(0x08|0x10) | byte(attributes)
		}
		if update.CreateTime != nil {
			record[13] = created.tenth
			binary.LittleEndian.PutUint16(record[14:16], created.clock)
			binary.LittleEndian.PutUint16(record[16:18], created.date)
		}
		if update.AccessTime != nil {
			binary.LittleEndian.PutUint16(record[18:20], accessed.date)
		}
		if update.ModTime != nil {
			binary.LittleEndian.PutUint16(record[22:24], modified.clock)
			binary.LittleEndian.PutUint16(record[24:26], modified.date)
		}
		v.setRecordCluster(record, item.cluster)
		if err := v.writeDirectoryAt(item.parent, item.recordOffset, record); err != nil {
			return err
		}
	}
	return v.syncBacking()
}

// HasOpenFiles reports live handles whose FAT chains a raw write could change.
func (v *Volume) HasOpenFiles() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.openFiles) != 0
}

// Flush synchronizes a still-mounted volume. When write ownership is
// transferred, finish publishes a clean FAT before a raw writer takes over.
func (v *Volume) Flush(ctx context.Context, finish bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.closed {
		return fs.ErrClosed
	}
	if !v.readOnly && finish {
		if err := v.setVolumeClean(true); err != nil {
			return err
		}
	}
	return v.syncBacking()
}

// ResumeWrites marks the volume active again without remounting it.
func (v *Volume) ResumeWrites() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return fs.ErrClosed
	}
	if v.readOnly {
		return diskfs.ErrWriteProtected
	}
	v.stateTracking = v.kind != fat12
	return v.setVolumeClean(false)
}

// Discard drops cache state after raw mutation. Its backing is a borrowed
// section of the image and has no independent open descriptor.
func (v *Volume) Discard() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
}

func (v *Volume) Close(ctx context.Context) error {
	if err := v.Flush(ctx, true); err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.backing.Close(); err != nil {
		return err
	}
	v.closed = true
	return nil
}

// fileRecord identifies a published directory entry within this mount.
type fileRecord struct {
	parent directory
	offset uint64
}

func recordOf(item entry) fileRecord {
	return fileRecord{parent: item.parent, offset: item.recordOffset}
}

type fileHandle struct {
	volume       *Volume
	item         entry
	chain        []uint32
	readable     bool
	writable     bool
	alwaysAppend bool
	closed       bool
}

func (h *fileHandle) currentLocked() (entry, []uint32, error) {
	if h.volume.readOnly {
		return h.item, h.chain, nil
	}
	entries, err := h.volume.readDirectory(h.item.parent)
	if err != nil {
		return entry{}, nil, err
	}
	for _, item := range entries {
		if sameEntry(h.item, item) && !item.directory() {
			chain, err := h.volume.exactFileChain(item)
			return item, chain, err
		}
	}
	return entry{}, nil, diskfs.ErrCorrupt
}

func (h *fileHandle) currentMutableLocked() (entry, []uint32, error) {
	item, chain, err := h.currentLocked()
	if err != nil {
		return entry{}, nil, err
	}
	if err := h.volume.requireExclusiveChain(chain); err != nil {
		return entry{}, nil, err
	}
	if err := h.volume.requireExclusiveDirectory(item.parent); err != nil {
		return entry{}, nil, err
	}
	return item, chain, nil
}

func (h *fileHandle) ReadAt(buffer []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.volume.closed {
		return 0, fs.ErrClosed
	}
	if h.closed {
		return 0, fs.ErrClosed
	}
	if !h.readable {
		return 0, fs.ErrPermission
	}
	item, chain, err := h.currentLocked()
	if err != nil {
		return 0, err
	}
	if len(buffer) == 0 {
		return 0, nil
	}
	if uint64(offset) >= uint64(item.size) {
		return 0, io.EOF
	}
	remaining := uint64(item.size) - uint64(offset)
	wantEOF := uint64(len(buffer)) > remaining
	if uint64(len(buffer)) > remaining {
		buffer = buffer[:remaining]
	}
	total := 0
	position := uint64(offset)
	for len(buffer) != 0 {
		chainIndex := position / h.volume.clusterSize
		within := position % h.volume.clusterSize
		chunk := h.volume.clusterSize - within
		if uint64(len(buffer)) < chunk {
			chunk = uint64(len(buffer))
		}
		if chainIndex >= uint64(len(chain)) {
			return total, diskfs.ErrCorrupt
		}
		n, err := h.volume.backing.ReadAt(buffer[:chunk], int64(h.volume.clusterOffset(chain[chainIndex])+within))
		total += n
		if n != int(chunk) {
			h.volume.noteIOError()
			if err == nil || errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return total, err
		}
		buffer = buffer[chunk:]
		position += chunk
	}
	if wantEOF {
		return total, io.EOF
	}
	return total, nil
}

func (h *fileHandle) WriteAt(buffer []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.volume.closed {
		return 0, fs.ErrClosed
	}
	if h.closed {
		return 0, fs.ErrClosed
	}
	if h.volume.readOnly {
		return 0, diskfs.ErrWriteProtected
	}
	if !h.writable {
		return 0, fs.ErrPermission
	}
	item, chain, err := h.currentMutableLocked()
	if err != nil {
		return 0, err
	}
	if item.attrs&byte(diskfs.AttributeReadOnly) != 0 {
		return 0, fs.ErrPermission
	}
	h.item, h.chain = item, chain
	if len(buffer) == 0 {
		return 0, nil
	}
	if h.alwaysAppend {
		offset = int64(h.item.size)
	}
	end := uint64(offset) + uint64(len(buffer))
	if end < uint64(offset) || end > sn.MaxUint32 {
		return 0, fs.ErrInvalid
	}
	oldSize := uint64(h.item.size)
	if end > uint64(h.item.size) {
		if err := h.volume.resizeFile(&h.item, &h.chain, end); err != nil {
			return 0, err
		}
	}
	rollbackGrowth := func(total int, writeErr error) (int, error) {
		if end <= oldSize {
			return total, writeErr
		}
		committed := oldSize
		writtenEnd := uint64(offset) + uint64(total)
		if writtenEnd > committed {
			committed = writtenEnd
		}
		if committed < end {
			if err := h.volume.resizeFile(&h.item, &h.chain, committed); err != nil {
				return total, err
			}
		}
		return total, writeErr
	}
	total := 0
	position := uint64(offset)
	for len(buffer) != 0 {
		chainIndex := position / h.volume.clusterSize
		within := position % h.volume.clusterSize
		chunk := h.volume.clusterSize - within
		if uint64(len(buffer)) < chunk {
			chunk = uint64(len(buffer))
		}
		if chainIndex >= uint64(len(h.chain)) {
			return rollbackGrowth(total, diskfs.ErrCorrupt)
		}
		n, err := h.volume.backing.WriteAt(buffer[:chunk], int64(h.volume.clusterOffset(h.chain[chainIndex])+within))
		total += n
		if n != int(chunk) {
			h.volume.noteIOError()
			if err == nil {
				err = io.ErrShortWrite
			}
			return rollbackGrowth(total, err)
		}
		buffer = buffer[chunk:]
		position += chunk
	}
	if err := h.volume.touchEntry(h.item, true); err != nil {
		return total, err
	}
	return total, nil
}
func (h *fileHandle) Stat(context.Context) (diskfs.Info, error) {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.volume.closed {
		return diskfs.Info{}, fs.ErrClosed
	}
	if h.closed {
		return diskfs.Info{}, fs.ErrClosed
	}
	item, _, err := h.currentLocked()
	if err != nil {
		return diskfs.Info{}, err
	}
	return h.volume.info(item, false), nil
}
func (h *fileHandle) Truncate(_ context.Context, size uint64) error {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.volume.closed {
		return fs.ErrClosed
	}
	if h.closed {
		return fs.ErrClosed
	}
	if h.volume.readOnly {
		return diskfs.ErrWriteProtected
	}
	if !h.writable {
		return fs.ErrPermission
	}
	item, chain, err := h.currentMutableLocked()
	if err != nil {
		return err
	}
	if item.attrs&byte(diskfs.AttributeReadOnly) != 0 {
		return fs.ErrPermission
	}
	h.item, h.chain = item, chain
	if err := h.volume.resizeFile(&h.item, &h.chain, size); err != nil {
		return err
	}
	return h.volume.touchEntry(h.item, true)
}
func (h *fileHandle) Sync(ctx context.Context) error {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.volume.closed {
		return fs.ErrClosed
	}
	if h.closed {
		return fs.ErrClosed
	}
	return h.volume.backing.Sync(ctx)
}
func (h *fileHandle) Close() error {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if h.closed {
		return nil
	}
	if !h.volume.closed && h.writable {
		if err := h.volume.syncBacking(); err != nil {
			return err
		}
	}
	if !h.volume.readOnly {
		key := recordOf(h.item)
		if h.volume.openFiles[key] <= 1 {
			delete(h.volume.openFiles, key)
		} else {
			h.volume.openFiles[key]--
		}
	}
	h.closed = true
	return nil
}

type fileIdentity struct {
	volume *Volume
	record fileRecord
}

func (fileIdentity) Domain() diskfs.ObjectDomain { return diskfs.ImageFileObject }

func (id fileIdentity) SameObject(other diskfs.ObjectIdentity) (bool, error) {
	object, ok := other.(fileIdentity)
	if !ok {
		return false, diskfs.ErrNotSupported
	}
	return id == object, nil
}

func (h *fileHandle) Identity(ctx context.Context) (diskfs.ObjectIdentity, error) {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.closed || h.volume.closed {
		return nil, fs.ErrClosed
	}
	return fileIdentity{h.volume, recordOf(h.item)}, nil
}

func (h *fileHandle) SetAttr(ctx context.Context, update diskfs.AttrUpdate) error {
	h.volume.mu.Lock()
	defer h.volume.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.closed || h.volume.closed {
		return fs.ErrClosed
	}
	// Metadata access is independent of permission to write or resize the
	// data. A read handle can retain a protected file while clearing its
	// read-only attribute on a writable volume.
	if h.volume.readOnly {
		return diskfs.ErrWriteProtected
	}
	if update.Size != nil && !h.writable {
		return diskfs.ErrReadOnly
	}
	item, _, err := h.currentMutableLocked()
	if err != nil {
		return err
	}
	return h.volume.setAttrLocked(item, update)
}

type memoryHandle struct {
	data []byte
	info diskfs.Info
}

func (h *memoryHandle) ReadAt(buffer []byte, offset int64) (int, error) {
	return bytes.NewReader(h.data).ReadAt(buffer, offset)
}
func (*memoryHandle) WriteAt([]byte, int64) (int, error)          { return 0, diskfs.ErrReadOnly }
func (h *memoryHandle) Stat(context.Context) (diskfs.Info, error) { return h.info, nil }
func (*memoryHandle) Truncate(context.Context, uint64) error      { return diskfs.ErrReadOnly }
func (*memoryHandle) Sync(context.Context) error                  { return nil }
func (*memoryHandle) Close() error                                { return nil }

func dotName(record []byte, count int) bool {
	for index := 0; index < 11; index++ {
		want := byte(' ')
		if index < count {
			want = '.'
		}
		if record[index] != want {
			return false
		}
	}
	return true
}

func validFATDate(value uint16) bool {
	day, month := value&0x1f, value>>5&0x0f
	return value != 0 && day >= 1 && day <= 31 && month >= 1 && month <= 12
}

func validFATDateTime(date, clock uint16) bool {
	return date == 0 && clock == 0 || validFATDate(date) && validFATClock(clock)
}

func validFATClock(value uint16) bool {
	return value&0x1f <= 29 && value>>5&0x3f <= 59 && value>>11&0x1f <= 23
}
