// SPDX-License-Identifier: GPL-3.0-or-later

package imagefs

import (
	"context"
	"errors"
	"io"
	"io/fs"

	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/fatfs"
)

func readVolume[T any](ctx context.Context, d *Directory, read func(*fatfs.Volume) (T, error)) (T, error) {
	d.image.mu.Lock()
	defer d.image.mu.Unlock()
	v, err := d.volumeLocked(ctx, false)
	if err != nil {
		var zero T
		return zero, err
	}
	return read(v)
}

func (d *Directory) write(ctx context.Context, operation func(*fatfs.Volume) error) error {
	d.image.mu.Lock()
	defer d.image.mu.Unlock()
	v, err := d.volumeLocked(ctx, true)
	if err != nil {
		return err
	}
	return operation(v)
}

func (d *Directory) Stat(ctx context.Context, path string) (diskfs.Info, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (diskfs.Info, error) { return v.Stat(ctx, path) })
}

func (d *Directory) Open(ctx context.Context, path string, options diskfs.OpenOptions) (diskfs.Handle, error) {
	d.image.mu.Lock()
	defer d.image.mu.Unlock()
	write := options.Flags&(diskfs.OpenWrite|diskfs.OpenCreate|diskfs.OpenTruncate|diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0
	v, err := d.volumeLocked(ctx, write)
	if err != nil {
		return nil, err
	}
	h, err := v.Open(ctx, path, options)
	if err != nil {
		return nil, err
	}
	return &handle{Handle: h, directory: d, volume: v, generation: d.generation}, nil
}

func (d *Directory) ReadDir(ctx context.Context, path string) ([]diskfs.DirEntry, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) ([]diskfs.DirEntry, error) { return v.ReadDir(ctx, path) })
}

func (d *Directory) ReadNativeDOSDir(ctx context.Context, path string) (diskfs.NativeDOSDirectory, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (diskfs.NativeDOSDirectory, error) {
		return v.ReadNativeDOSDir(ctx, path)
	})
}

func (d *Directory) FreeBytes(ctx context.Context) (uint64, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (uint64, error) { return v.FreeBytes(ctx) })
}

func (d *Directory) TotalBytes(ctx context.Context) (uint64, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (uint64, error) { return v.TotalBytes(ctx) })
}

func (d *Directory) FATGeometry(ctx context.Context) (diskfs.FATGeometry, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (diskfs.FATGeometry, error) { return v.FATGeometry(ctx) })
}

func (d *Directory) FATAllocation(ctx context.Context) (diskfs.FATAllocation, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) (diskfs.FATAllocation, error) {
		return v.FATAllocation(ctx)
	})
}

func (d *Directory) VolumeRevision() uint64 {
	d.image.mu.Lock()
	defer d.image.mu.Unlock()
	return d.revisionLocked()
}

func (d *Directory) sectorRangeLocked(ctx context.Context, sector uint32, bytes int) (section, error) {
	i := d.image
	if i.closed {
		return section{}, fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return section{}, err
	}
	if bytes%SectorSize != 0 {
		return section{}, diskfs.ErrInvalidArgument
	}
	backing, err := i.sectionFor(d.number)
	if err != nil {
		return section{}, err
	}
	offset := int64(sector) * SectorSize
	if offset > backing.length || int64(bytes) > backing.length-offset {
		return section{}, io.EOF
	}
	return backing, nil
}

func (d *Directory) ReadVolumeSectors(ctx context.Context, sector uint32, data []byte) error {
	i := d.image
	i.mu.Lock()
	defer i.mu.Unlock()
	backing, err := d.sectorRangeLocked(ctx, sector, len(data))
	if err != nil {
		return err
	}
	return i.transferSectorsLocked(backing.start+int64(sector)*SectorSize, data, false, nil)
}

// WriteVolumeSectors serializes a sector write with file access to the same
// volume. A partial write also invalidates that volume's cached metadata.
func (d *Directory) WriteVolumeSectors(ctx context.Context, sector uint32, data []byte) error {
	i := d.image
	i.mu.Lock()
	defer i.mu.Unlock()
	backing, err := d.sectorRangeLocked(ctx, sector, len(data))
	if err != nil {
		return err
	}
	return d.writeSectorsLocked(ctx, backing, int64(sector)*SectorSize, data)
}

func (d *Directory) writeSectorsLocked(ctx context.Context, backing section, offset int64, data []byte) error {
	i := d.image
	if i.readOnly {
		return diskfs.ErrWriteProtected
	}
	if i.rawWriter {
		return diskfs.ErrReadOnly
	}
	if len(data) == 0 {
		return nil
	}
	if offset != 0 && (!d.mirror.known || d.mirror.imageGeneration != i.generation) {
		if _, err := d.volumeLocked(ctx, false); err != nil && !sectorOnlyError(err) {
			return err
		}
	}
	if err := d.suspendLocked(ctx); err != nil {
		return err
	}
	revision := d.modified
	var err error
	mirror := d.mirror
	switch {
	case offset == 0:
		// The transfer can replace the BPB and the entire FAT layout.
		err = i.transferSectorsLocked(backing.start, data, true, &d.modified)
		if d.modified != revision {
			d.mirror.known = false
		}
	case mirror.size == 0 || offset >= mirror.offset+2*mirror.size || offset+int64(len(data)) <= mirror.offset:
		err = i.transferSectorsLocked(backing.start+offset, data, true, &d.modified)
	default:
		err = d.writeMirroredSectorsLocked(backing.start, offset, data)
	}
	return errors.Join(err, i.syncLocked())
}

type fatMirror struct {
	offset, size    int64
	imageGeneration uint64
	known           bool
}

func (d *Directory) writeMirroredSectorsLocked(start, offset int64, data []byte) error {
	i, mirror := d.image, d.mirror
	for chunk := range len(data) / SectorSize {
		sector := offset + int64(chunk)*SectorSize
		block := data[chunk*SectorSize : (chunk+1)*SectorSize]
		if sector < mirror.offset || sector >= mirror.offset+2*mirror.size {
			if err := i.transferSectorsLocked(start+sector, block, true, &d.modified); err != nil {
				return err
			}
			continue
		}
		first := start + mirror.offset + (sector-mirror.offset)%mirror.size
		second := first + mirror.size
		var originalFirst, originalSecond [SectorSize]byte
		if _, err := i.readAt(originalFirst[:], first); err != nil {
			return err
		}
		if _, err := i.readAt(originalSecond[:], second); err != nil {
			return err
		}
		write := func(offset int64, bytes []byte) error {
			return i.transferSectorsLocked(offset, bytes, true, &d.modified)
		}
		if err := write(first, block); err != nil {
			return errors.Join(err, write(first, originalFirst[:]))
		}
		if err := write(second, block); err != nil {
			return errors.Join(err, write(first, originalFirst[:]), write(second, originalSecond[:]))
		}
	}
	return nil
}

// WriteMountedSector lets a controller address the whole disk while granting
// writes only within a mounted partition (or a mounted unpartitioned volume).
func (i *Image) WriteMountedSector(ctx context.Context, sector uint32, data *[SectorSize]byte) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fs.ErrClosed
	}
	if i.file == nil {
		return diskfs.ErrNoMedium
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	offset := int64(sector) * SectorSize
	if offset >= i.size {
		return io.EOF
	}
	if d := i.partitions[0]; d != nil {
		return d.writeSectorsLocked(ctx, section{image: i, length: i.size}, offset, data[:])
	}
	parts, err := i.partitionTableLocked()
	if err != nil {
		return err
	}
	for _, part := range parts {
		d := i.partitions[part.Number]
		if d != nil && uint64(offset) >= part.Offset && uint64(offset)+SectorSize <= part.Offset+part.Size {
			backing := section{i, int64(part.Offset), int64(part.Size)}
			return d.writeSectorsLocked(ctx, backing, offset-backing.start, data[:])
		}
	}
	return diskfs.ErrWriteProtected
}

func (d *Directory) VolumeLabel(ctx context.Context) ([11]byte, error) {
	return readVolume(ctx, d, func(v *fatfs.Volume) ([11]byte, error) { return v.VolumeLabel(ctx) })
}

func (d *Directory) Mkdir(ctx context.Context, path string, mode fs.FileMode) error {
	return d.write(ctx, func(v *fatfs.Volume) error { return v.Mkdir(ctx, path, mode) })
}

func (d *Directory) Remove(ctx context.Context, path string, directory bool) error {
	return d.write(ctx, func(v *fatfs.Volume) error { return v.Remove(ctx, path, directory) })
}

func (d *Directory) Rename(ctx context.Context, oldPath, newPath string) error {
	return d.write(ctx, func(v *fatfs.Volume) error { return v.Rename(ctx, oldPath, newPath) })
}

func (d *Directory) RemoveOpen(ctx context.Context, path string, retained diskfs.Handle) error {
	h, ok := retained.(*handle)
	if !ok || h == nil || h.directory != d {
		return diskfs.ErrInvalidArgument
	}
	return h.change(ctx, func() error { return h.volume.RemoveOpen(ctx, path, h.Handle) })
}

func (d *Directory) RenameOpen(ctx context.Context, oldPath, newPath string, retained diskfs.Handle) error {
	h, ok := retained.(*handle)
	if !ok || h == nil || h.directory != d {
		return diskfs.ErrInvalidArgument
	}
	return h.change(ctx, func() error { return h.volume.RenameOpen(ctx, oldPath, newPath, h.Handle) })
}

func (d *Directory) SetAttr(ctx context.Context, path string, update diskfs.AttrUpdate) error {
	return d.write(ctx, func(v *fatfs.Volume) error { return v.SetAttr(ctx, path, update) })
}

// The parent image owns the lifetime of all its mounted partitions.
func (*Directory) Close(context.Context) error { return nil }

type handle struct {
	diskfs.Handle
	directory  *Directory
	volume     *fatfs.Volume
	generation uint64
}

func handleCall[T any](ctx context.Context, h *handle, write bool, call func() (T, error)) (T, error) {
	i := h.directory.image
	i.mu.Lock()
	defer i.mu.Unlock()
	var zero T
	if h.generation != h.directory.revisionLocked() {
		return zero, diskfs.ErrMediaChanged
	}
	v, err := h.directory.volumeLocked(ctx, write)
	if err != nil {
		return zero, err
	}
	if v != h.volume {
		return zero, diskfs.ErrMediaChanged
	}
	return call()
}

func (h *handle) change(ctx context.Context, call func() error) error {
	_, err := handleCall(ctx, h, true, func() (struct{}, error) { return struct{}{}, call() })
	return err
}

func (h *handle) ReadAt(p []byte, off int64) (int, error) {
	return handleCall(context.Background(), h, false, func() (int, error) { return h.Handle.ReadAt(p, off) })
}

func (h *handle) WriteAt(p []byte, off int64) (int, error) {
	return handleCall(context.Background(), h, true, func() (int, error) { return h.Handle.WriteAt(p, off) })
}

func (h *handle) Stat(ctx context.Context) (diskfs.Info, error) {
	return handleCall(ctx, h, false, func() (diskfs.Info, error) { return h.Handle.Stat(ctx) })
}

func (h *handle) Truncate(ctx context.Context, size uint64) error {
	return h.change(ctx, func() error { return h.Handle.Truncate(ctx, size) })
}

func (h *handle) Sync(ctx context.Context) error {
	_, err := handleCall(ctx, h, false, func() (struct{}, error) { return struct{}{}, h.Handle.Sync(ctx) })
	return err
}

func (h *handle) SetAttr(ctx context.Context, update diskfs.AttrUpdate) error {
	setter, ok := h.Handle.(diskfs.HandleAttrSetter)
	if !ok {
		return diskfs.ErrNotSupported
	}
	return h.change(ctx, func() error { return setter.SetAttr(ctx, update) })
}

func (h *handle) Identity(ctx context.Context) (diskfs.ObjectIdentity, error) {
	provider, ok := h.Handle.(diskfs.HandleIdentityProvider)
	if !ok {
		return nil, diskfs.ErrNotSupported
	}
	return handleCall(ctx, h, false, func() (diskfs.ObjectIdentity, error) { return provider.Identity(ctx) })
}

func (h *handle) Close() error {
	i := h.directory.image
	i.mu.Lock()
	defer i.mu.Unlock()
	if h.generation != h.directory.revisionLocked() {
		h.volume.Discard()
	}
	return h.Handle.Close()
}
