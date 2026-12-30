// SPDX-License-Identifier: GPL-3.0-or-later

// Package imagefs shares a disk image between a FAT filesystem and a block device.
package imagefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"

	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/diskpart"
	"go.one-one.info/emulation/diskfs/fatfs"
	sn "go.one-one.info/sn-go"
)

const SectorSize = 512

type cachedSector struct {
	number int64
	valid  bool
	data   [SectorSize]byte
}

type partitionTable struct {
	generation uint64
	partitions []diskpart.Partition
}

// Image owns the exclusive host handle. Its mutex covers entire FAT calls and
// individual controller transfers, including changes in write ownership.
type Image struct {
	mu         sync.Mutex
	file       *os.File
	size       int64
	readOnly   bool
	rawWriter  bool
	rawPhase   bool
	dirty      bool
	closed     bool
	generation uint64
	sequence   uint64
	cache      [128]cachedSector
	table      *partitionTable
	partitions map[uint32]*Directory
}

func New(file *os.File, size int64, readOnly bool) (*Image, error) {
	if size <= 0 || size%SectorSize != 0 || size/SectorSize > sn.MaxUint32 {
		return nil, fmt.Errorf("invalid image size %d", size)
	}
	return &Image{file: file, size: size, readOnly: readOnly, partitions: make(map[uint32]*Directory)}, nil
}

func (i *Image) Sectors() uint32 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return uint32(i.size / SectorSize)
}

func (i *Image) ReadOnly() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.readOnly
}

func (i *Image) RawWriter() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.rawWriter
}

func (i *Image) syncLocked() error {
	if !i.dirty {
		return nil
	}
	if err := i.file.Sync(); err != nil {
		return err
	}
	i.dirty = false
	return nil
}

func (i *Image) Sync() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fs.ErrClosed
	}
	if i.file == nil {
		return diskfs.ErrNoMedium
	}
	return i.syncLocked()
}

func (i *Image) readAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	total := 0
	for len(p) > 0 && off < i.size {
		number, within := off/SectorSize, int(off%SectorSize)
		line := &i.cache[number%int64(len(i.cache))]
		if !line.valid || line.number != number {
			line.valid = false
			if _, err := i.file.ReadAt(line.data[:], number*SectorSize); err != nil {
				return total, err
			}
			line.number, line.valid = number, true
		}
		n := copy(p, line.data[within:])
		p, off, total = p[n:], off+int64(n), total+n
	}
	if len(p) != 0 {
		return total, io.EOF
	}
	return total, nil
}

func (i *Image) writeAt(p []byte, off int64) (int, error) {
	if off < 0 || off > i.size || int64(len(p)) > i.size-off {
		return 0, fs.ErrInvalid
	}
	n, err := i.file.WriteAt(p, off)
	if n > 0 {
		i.dirty = true
		for number := off / SectorSize; number <= (off+int64(n)-1)/SectorSize; number++ {
			line := &i.cache[number%int64(len(i.cache))]
			if line.number == number {
				line.valid = false
			}
		}
	}
	return n, err
}

// Sector starts a raw access phase only for an actual sector transfer.
func (i *Image) Sector(sector uint32, data *[SectorSize]byte, write bool) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fs.ErrClosed
	}
	if i.file == nil {
		return diskfs.ErrNoMedium
	}
	if int64(sector) >= i.size/SectorSize {
		return io.EOF
	}
	if write && (i.readOnly || !i.rawWriter) {
		return diskfs.ErrReadOnly
	}
	return i.transferSectorsLocked(int64(sector)*SectorSize, data[:], write, &i.generation)
}

// Callers translate and check the range and own the image lock.
func (i *Image) transferSectorsLocked(offset int64, data []byte, write bool, revision *uint64) error {
	if len(data) == 0 {
		return nil
	}
	if !i.rawPhase {
		if err := i.syncLocked(); err != nil {
			return err
		}
		i.rawPhase = true
	}
	if !write {
		_, err := i.readAt(data, offset)
		return err
	}
	n, err := i.writeAt(data, offset)
	if n > 0 {
		*revision = i.nextRevisionLocked()
	}
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func (i *Image) nextRevisionLocked() uint64 {
	i.sequence++
	return i.sequence
}

// suspendVolumesLocked allows the next filesystem writer to resume from
// synchronized metadata if the raw access leaves the image unchanged.
func (i *Image) suspendVolumesLocked(ctx context.Context) error {
	for _, d := range i.partitions {
		if err := d.suspendLocked(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (i *Image) SetRawWriter(ctx context.Context, raw bool) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fs.ErrClosed
	}
	if i.file == nil {
		return diskfs.ErrNoMedium
	}
	if i.rawWriter == raw {
		return nil
	}
	if i.readOnly {
		return diskfs.ErrReadOnly
	}
	if raw {
		if err := i.suspendVolumesLocked(ctx); err != nil {
			return err
		}
	}
	if err := i.syncLocked(); err != nil {
		return err
	}
	i.rawWriter = raw
	for _, d := range i.partitions {
		d.resumeWrites = true
	}
	return nil
}

// section borrows the image lock held by its enclosing filesystem operation.
type section struct {
	image         *Image
	start, length int64
}

func (s section) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= s.length {
		return 0, io.EOF
	}
	if int64(len(p)) > s.length-off {
		n, err := s.image.readAt(p[:s.length-off], s.start+off)
		if err == nil {
			err = io.EOF
		}
		return n, err
	}
	return s.image.readAt(p, s.start+off)
}

func (s section) WriteAt(p []byte, off int64) (int, error) {
	if s.image.readOnly || s.image.rawWriter {
		return 0, diskfs.ErrReadOnly
	}
	if off < 0 || off > s.length || int64(len(p)) > s.length-off {
		return 0, fs.ErrInvalid
	}
	return s.image.writeAt(p, s.start+off)
}

func (s section) Stat(context.Context) (diskfs.Info, error) {
	return diskfs.Info{Size: uint64(s.length), Type: diskfs.TypeRegular | diskfs.TypeSeekable}, nil
}
func (s section) Truncate(context.Context, uint64) error { return diskfs.ErrNotSupported }
func (s section) Sync(context.Context) error             { return s.image.syncLocked() }
func (s section) Close() error                           { return nil }

func (i *Image) OpenPartition(ctx context.Context, number, codepage uint32) (*Directory, error) {
	return i.openPartition(ctx, number, codepage, false)
}

// OpenVolume maps a partition for sector access even when its contents
// cannot be mounted as FAT. File operations report the mount error.
func (i *Image) OpenVolume(ctx context.Context, number, codepage uint32) (*Directory, error) {
	return i.openPartition(ctx, number, codepage, true)
}

func (i *Image) openPartition(ctx context.Context, number, codepage uint32, allowSectorOnly bool) (*Directory, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d := i.partitions[number]
	if d == nil {
		if len(i.partitions) != 0 && (number == 0 || i.partitions[0] != nil) {
			return nil, fmt.Errorf("whole-disk and partition mappings overlap: %w", diskfs.ErrInvalidArgument)
		}
		d = &Directory{image: i, number: number, codepage: codepage}
	}
	if _, err := d.volumeLocked(ctx, false); err != nil && (!allowSectorOnly || !sectorOnlyError(err)) {
		return nil, err
	}
	d.allowSectorOnly = d.allowSectorOnly || allowSectorOnly
	i.partitions[number] = d
	return d, nil
}

func sectorOnlyError(err error) bool {
	return errors.Is(err, diskfs.ErrNotSupported) || errors.Is(err, diskfs.ErrCorrupt)
}

func (i *Image) sectionFor(number uint32) (section, error) {
	if i.file == nil {
		return section{}, diskfs.ErrNoMedium
	}
	whole := section{image: i, length: i.size}
	if number == 0 {
		return whole, nil
	}
	parts, err := i.partitionTableLocked()
	if err != nil {
		return section{}, err
	}
	for _, p := range parts {
		if p.Number == number {
			return section{i, int64(p.Offset), int64(p.Size)}, nil
		}
	}
	return section{}, fmt.Errorf("MBR partition %d: %w", number, diskfs.ErrNotExist)
}

func (i *Image) partitionTableLocked() ([]diskpart.Partition, error) {
	if i.table != nil && i.table.generation == i.generation {
		return i.table.partitions, nil
	}
	parts, err := diskpart.Scan(section{image: i, length: i.size}, uint64(i.size))
	if err != nil {
		return nil, err
	}
	i.table = &partitionTable{generation: i.generation, partitions: parts}
	return parts, nil
}

func (i *Image) Close(ctx context.Context) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil
	}
	var err error
	for _, d := range i.partitions {
		if d.volume == nil {
			continue
		}
		if !i.rawWriter && d.generation == d.revisionLocked() && !i.readOnly {
			err = errors.Join(err, d.volume.Close(ctx))
		}
		d.volume.Discard()
	}
	i.closed = true
	if i.file == nil {
		return err
	}
	return errors.Join(err, i.syncLocked(), i.file.Close())
}

type Directory struct {
	image            *Image
	volume           *fatfs.Volume
	number, codepage uint32
	generation       uint64
	modified         uint64
	resumeWrites     bool
	allowSectorOnly  bool
	mountErr         error
	mirror           fatMirror
}

// SectorOnly reports whether the last mount attempt found no usable FAT.
func (d *Directory) SectorOnly() bool {
	d.image.mu.Lock()
	defer d.image.mu.Unlock()
	return sectorOnlyError(d.mountErr)
}

func (d *Directory) revisionLocked() uint64 {
	return max(d.modified, d.image.generation)
}

func (d *Directory) suspendLocked(ctx context.Context) error {
	if d.volume == nil || d.generation != d.revisionLocked() {
		return nil
	}
	d.resumeWrites = true
	if err := d.volume.Flush(ctx, true); err != nil {
		return err
	}
	d.refreshMirrorLocked()
	return nil
}

func (d *Directory) refreshMirrorLocked() {
	offset, size := d.volume.MirroredFATPair()
	d.mirror = fatMirror{offset: offset, size: size, imageGeneration: d.image.generation, known: true}
}

func (d *Directory) volumeLocked(ctx context.Context, write bool) (*fatfs.Volume, error) {
	i := d.image
	if i.closed {
		return nil, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.file == nil {
		return nil, diskfs.ErrNoMedium
	}
	if write && i.readOnly {
		return nil, diskfs.ErrWriteProtected
	}
	if write && i.rawWriter {
		return nil, diskfs.ErrReadOnly
	}
	i.rawPhase = false
	revision := d.revisionLocked()
	if d.generation != revision {
		if d.volume != nil {
			d.volume.Discard()
		}
		d.volume = nil
		d.mountErr = nil
	}
	if d.mountErr != nil {
		return nil, d.fileSystemError(d.mountErr)
	}
	if d.volume == nil {
		backing, err := i.sectionFor(d.number)
		if err != nil {
			return nil, err
		}
		v, err := (&fatfs.Driver{}).Mount(ctx, backing, d.codepage, i.readOnly)
		if err != nil {
			if sectorOnlyError(err) {
				d.mountErr, d.generation = err, revision
				d.mirror = fatMirror{imageGeneration: i.generation, known: true}
			}
			return nil, d.fileSystemError(err)
		}
		d.volume, d.generation, d.resumeWrites = v, revision, true
		d.refreshMirrorLocked()
	}
	if write && d.resumeWrites {
		if err := d.volume.ResumeWrites(); err != nil {
			return nil, err
		}
		d.resumeWrites = false
	}
	return d.volume, nil
}

func (d *Directory) fileSystemError(err error) error {
	if d.allowSectorOnly && errors.Is(err, diskfs.ErrCorrupt) {
		return errors.Join(diskfs.ErrNotSupported, err)
	}
	return err
}
