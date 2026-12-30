// SPDX-License-Identifier: GPL-3.0-or-later
// Package vbdos exposes CP/M-family FCB file services over a DOS filesystem.
package vbdos

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"syscall"

	"go.one-one.info/dos83"
	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/dosfs"
	sn "go.one-one.info/sn-go"
)

const (
	fcbDrive  = 0x00
	fcbName   = 0x01
	fcbExtent = 0x0c
	fcbS1     = 0x0d
	fcbS2     = 0x0e
	fcbRC     = 0x0f
	fcbSize   = 0x10
	fcbCookie = 0x18
	fcbCR     = 0x20
	fcbRN     = 0x21
	fcbRNov   = 0x23
)

// FCB offsets are exported for guest-specific routing which must inspect
// device and status fields before choosing the virtual or ROM implementation.
const (
	FCBDrive  = fcbDrive
	FCBName   = fcbName
	FCBExtent = fcbExtent
	FCBS1     = fcbS1
	FCBS2     = fcbS2
	FCBRC     = fcbRC
	FCBSize   = fcbSize
	FCBCookie = fcbCookie
	FCBCR     = fcbCR
	FCBRN     = fcbRN
	FCBRNov   = fcbRNov
)

// DirectoryFormat selects the directory record ABI written by Find First/Next.
type DirectoryFormat uint8

const (
	DirectoryCPM22 DirectoryFormat = iota
	DirectoryMSXDOS1
)

// Guest is the only machine-dependent seam. ReadBlock and WriteBlock may
// temporarily change guest mappings, as MSX-DOS does for DMA in its TPA.
type Guest interface {
	LoadByte(address uint16) byte
	StoreByte(address uint16, value byte)
	ReadBlock(address uint16, size int) ([]byte, bool)
	WriteBlock(address uint16, data []byte) bool
	DMA() uint16
	DefaultDrive() byte
}

type dosFile struct {
	path       string // captured root-relative path, independent of later CWD changes
	alias      dos83.Name
	size       uint64
	attr       byte
	cluster    uint32
	date, time uint16
}

type dosDrive struct {
	files []dosFile
}

type dosOpen struct {
	cookie   uint64
	drive    int
	physical int
	revision uint64
	file     dosFile
	handle   diskfs.Handle
	writable bool
	active   bool
	position uint64
}

type dosSearch struct {
	drive    int
	physical int
	revision uint64
	spec     dos83.Name
	extent   byte
	files    []dosFile
	index    int
	excluded byte
}

// Engine owns FCB handles/searches and either owns or borrows DOS file views.
type Engine struct {
	ctx         context.Context
	msxdos1     bool
	msxdos2     bool
	files       *dosfs.Files
	directories []string // host binding state; a guest adapter may supply it from RAM
	guest       Guest
	gen         *dos83.Generator
	format      DirectoryFormat
	drives      []dosDrive
	opens       map[uint64]*dosOpen
	cookie      uint64
	search      dosSearch
}

// fcbCall borrows the engine's disk state for one serialized invocation.
type fcbCall struct {
	*Engine
	guest   Guest
	ctx     context.Context
	failure error
}

func (v *Engine) defaultCall() *fcbCall {
	return &fcbCall{Engine: v, guest: v.guest, ctx: v.ctx}
}

// FCBOptions selects a guest record ABI over a borrowed shared filesystem.
// It does not configure roots or codepages: those belong to dosfs.Files.
type FCBOptions struct {
	Context         context.Context
	MSXDOS1         bool
	MSXDOS2         bool // separate measured policy; use CallDOS2 with an operation-local guest
	DirectoryFormat DirectoryFormat
	Directories     []string
}

// NewFCB borrows a shared file service. Closing/resetting this adapter releases
// its FCB handles/searches, never another adapter's views or file handles.
// MSXDOS2 requires a nil guest and no copied directories: CallDOS2 borrows the
// serialized invocation's snapshot instead of retaining another owner's RAM.
func NewFCB(files *dosfs.Files, guest Guest, options FCBOptions) (*Engine, error) {
	if files == nil || guest == nil && !options.MSXDOS2 || options.MSXDOS2 && (options.MSXDOS1 || guest != nil || len(options.Directories) != 0) || options.DirectoryFormat > DirectoryMSXDOS1 || len(options.Directories) > files.Drives() {
		return nil, diskfs.ErrInvalidArgument
	}
	generator, err := dos83.New(files.Codepage())
	if err != nil {
		return nil, err
	}
	directories := make([]string, files.Drives())
	for i := range directories {
		directories[i] = "/"
		if i < len(options.Directories) && options.Directories[i] != "" {
			directories[i], err = dosfs.Resolve("/", options.Directories[i])
			if err != nil {
				return nil, err
			}
		}
	}
	if options.MSXDOS2 {
		directories = nil
	}
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return &Engine{ctx: ctx, msxdos1: options.MSXDOS1 || options.MSXDOS2, msxdos2: options.MSXDOS2, files: files, guest: guest, gen: generator,
		format: options.DirectoryFormat, drives: make([]dosDrive, files.Drives()), directories: directories,
		opens: make(map[uint64]*dosOpen), cookie: 1}, nil
}

// Flush commits writable host capabilities without closing FCBs, resetting
// their positions or changing the caller's selected drive and DMA.
func (v *Engine) Flush() error {
	var result error
	for _, open := range v.opens {
		if open.handle != nil && open.writable {
			result = errors.Join(result, open.handle.Sync(v.ctx))
		}
	}
	return result
}

func (v *Engine) Close() error {
	var result error
	for cookie, open := range v.opens {
		if open.handle != nil {
			if v.msxdos2 {
				result = errors.Join(result, open.handle.Sync(context.WithoutCancel(v.ctx)))
			}
			result = errors.Join(result, open.handle.Close())
		}
		delete(v.opens, cookie)
	}
	for index := range v.drives {
		v.drives[index] = dosDrive{}
	}
	v.search = dosSearch{}
	return result
}

func DriveNode(drive int) string { return string(rune('A'+drive)) + ":" }

func DriveIndex(node string) (int, bool) {
	if len(node) != 2 || node[1] != ':' || node[0] < 'A' || node[0] > 'P' {
		return 0, false
	}
	return int(node[0] - 'A'), true
}

func dosAttributes(info diskfs.Info) byte {
	result := byte(0x20)
	if info.IsDir() {
		result |= 0x10
	}
	if info.Attributes&diskfs.AttributeReadOnly != 0 {
		result |= 0x01
	}
	if info.Attributes&diskfs.AttributeHidden != 0 {
		result |= 0x02
	}
	if info.Attributes&diskfs.AttributeSystem != 0 {
		result |= 0x04
	}
	return result
}

func (v *fcbCall) scanDrive(ctx context.Context, drive int) bool {
	if drive < 0 || drive >= len(v.drives) {
		return false
	}
	directory, err := v.directory(drive)
	if err != nil {
		v.failed(err)
		return false
	}
	return v.scanDirectory(ctx, drive, directory)
}

func (v *fcbCall) scanDirectory(ctx context.Context, drive int, directory string) bool {
	entries, err := v.files.ReadDir(ctx, drive, directory)
	if err != nil {
		v.failed(err)
		v.drives[drive].files = nil
		return false
	}
	files := make([]dosFile, 0, len(entries))
	for _, entry := range entries {
		alias, err := v.gen.Parse(entry.Name)
		if err != nil {
			v.drives[drive].files = nil
			return false
		}
		date, stamp := uint16(0), uint16(0)
		if year := entry.Info.ModTime.Year(); year >= 1980 && year <= 2107 {
			date = uint16(year-1980)<<9 | uint16(entry.Info.ModTime.Month())<<5 | uint16(entry.Info.ModTime.Day())
			stamp = uint16(entry.Info.ModTime.Hour())<<11 | uint16(entry.Info.ModTime.Minute())<<5 | uint16(entry.Info.ModTime.Second()/2)
		}
		files = append(files, dosFile{
			date: date, time: stamp,
			path: path.Join(directory, entry.Name), alias: alias, size: entry.Info.Size,
			attr: v.attributes(entry.Info), cluster: entry.Info.FATStartCluster,
		})
	}
	v.drives[drive].files = files
	return true
}

func (v *Engine) resetDrive(drive int) {
	if drive < 0 || drive >= len(v.drives) {
		return
	}
	for cookie, open := range v.opens {
		if open.drive != drive {
			continue
		}
		if open.handle != nil {
			_ = open.handle.Close()
		}
		delete(v.opens, cookie)
	}
	v.drives[drive] = dosDrive{}
	if v.search.files != nil && v.search.drive == drive {
		v.search = dosSearch{}
	}
}

func (v *Engine) resetAllDrives() {
	for drive := range v.drives {
		v.resetDrive(drive)
	}
	v.search = dosSearch{}
}

func (v *Engine) OpenSystemFile(ctx context.Context, drive int, visible string) (diskfs.Handle, uint64, error) {
	if !v.files.Available(drive) {
		return nil, 0, diskfs.ErrNotExist
	}
	if _, err := v.gen.Parse(visible); err != nil {
		return nil, 0, err
	}
	name := "/" + visible
	info, err := v.files.Stat(ctx, drive, name)
	if err != nil {
		return nil, 0, err
	}
	if info.Type&diskfs.TypeRegular == 0 {
		return nil, 0, diskfs.ErrInvalidArgument
	}
	handle, err := v.files.Open(ctx, drive, name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	return handle, info.Size, err
}

type fcbView struct {
	memory  Guest
	address uint16
}

func (f fcbView) get(offset uint16) byte { return f.memory.LoadByte(f.address + offset) }
func (f fcbView) put(offset uint16, value byte) {
	f.memory.StoreByte(f.address+offset, value)
}
func (f fcbView) u16(offset uint16) uint16 {
	return uint16(f.get(offset)) | uint16(f.get(offset+1))<<8
}
func (f fcbView) put16(offset uint16, value uint16) {
	f.put(offset, byte(value))
	f.put(offset+1, byte(value>>8))
}
func (f fcbView) u32(offset uint16) uint32 {
	return uint32(f.get(offset)) | uint32(f.get(offset+1))<<8 |
		uint32(f.get(offset+2))<<16 | uint32(f.get(offset+3))<<24
}
func (f fcbView) put32(offset uint16, value uint32) {
	for index := uint16(0); index < 4; index++ {
		f.put(offset+index, byte(value>>(index*8)))
	}
}
func (f fcbView) u64(offset uint16) uint64 {
	var value uint64
	for index := uint16(0); index < 8; index++ {
		value |= uint64(f.get(offset+index)) << (index * 8)
	}
	return value
}
func (f fcbView) put64(offset uint16, value uint64) {
	for index := uint16(0); index < 8; index++ {
		f.put(offset+index, byte(value>>(index*8)))
	}
}
func (f fcbView) name(offset uint16) dos83.Name {
	var name dos83.Name
	for index := range name {
		name[index] = f.get(offset + uint16(index))
	}
	return name
}
func (f fcbView) putName(name dos83.Name) {
	for index, value := range name {
		f.put(fcbName+uint16(index), value)
	}
}

func matchDOSName(name, spec dos83.Name) bool {
	for index, value := range spec {
		if value != '?' && name[index] != value {
			return false
		}
	}
	return true
}

func normalizeDOSSpec(generator *dos83.Generator, name dos83.Name, wildcard bool) (dos83.Name, bool) {
	probe := name
	var wildcards [len(dos83.Name{})]bool
	for index, value := range probe {
		if value != '?' {
			continue
		}
		if !wildcard {
			return dos83.Name{}, false
		}
		wildcards[index] = true
		probe[index] = 'A'
	}
	normalized, err := generator.Normalize(probe)
	if err != nil {
		return dos83.Name{}, false
	}
	for index, present := range wildcards {
		if present {
			normalized[index] = '?'
		}
	}
	return normalized, true
}

func (v *fcbCall) driveForFCB(fcb fcbView) (int, bool) {
	drive := fcb.get(fcbDrive)
	if drive == '?' {
		drive = 0
	}
	drive &= 0x0f
	if drive == 0 {
		drive = v.guest.DefaultDrive() + 1
	}
	index := int(drive) - 1
	return index, v.scanDrive(v.ctx, index)
}

func (v *fcbCall) searchForFCB(fcb fcbView) (dosSearch, bool) {
	drive, ok := v.driveForFCB(fcb)
	if !ok {
		return dosSearch{}, false
	}
	spec, valid := normalizeDOSSpec(v.gen, fcb.name(fcbName), true)
	if !valid {
		return dosSearch{}, false
	}
	files := append([]dosFile(nil), v.drives[drive].files...)
	excluded := byte(0x10)
	if v.msxdos1 {
		excluded |= 4
	}
	return dosSearch{
		drive: drive, physical: v.files.PhysicalDrive(drive), revision: v.files.VolumeRevision(drive),
		spec: spec, extent: fcb.get(fcbExtent), files: files, excluded: excluded,
	}, true
}

func (search *dosSearch) next() (dosFile, bool) {
	for search.index < len(search.files) {
		file := search.files[search.index]
		search.index++
		if file.attr&search.excluded != 0 || !matchDOSName(file.alias, search.spec) {
			continue
		}
		if search.extent != 0 && file.size <= uint64(search.extent)<<14 {
			continue
		}
		return file, true
	}
	return dosFile{}, false
}

func (v *Engine) nextCookie() uint64 {
	if v.msxdos1 {
		v.cookie = (v.cookie &^ 255) + 0x140 // device ID 40h, unique private token
	} else {
		v.cookie++
	}
	if v.cookie == 0 {
		v.cookie = 1
	}
	return v.cookie
}

func (v *Engine) newOpen(fcb fcbView, drive int, file dosFile, handle diskfs.Handle, writable bool) *dosOpen {
	cookie := v.nextCookie()
	if v.msxdos1 {
		cookie += uint64(drive)
	}
	open := &dosOpen{
		cookie: cookie, drive: drive, physical: v.files.PhysicalDrive(drive), revision: v.files.VolumeRevision(drive),
		file: file, handle: handle, writable: writable, active: handle != nil,
	}
	v.opens[cookie] = open
	fcb.put64(fcbCookie, cookie)
	return open
}

func (v *Engine) sameMedium(open *dosOpen) bool {
	return open.revision == v.files.Physical().VolumeRevision(open.physical)
}

// HasOpenFiles reports active FCB opens on a physical drive's current medium.
// OPEN can be active before the first I/O acquires a backing handle, and DOS1
// retains its FCB cookie after CLOSE for subsequent operations.
func (v *Engine) HasOpenFiles(physical int) bool {
	for _, open := range v.opens {
		if open.active && open.physical == physical && v.sameMedium(open) {
			return true
		}
	}
	return false
}

type fcbLookup uint8

const (
	fcbOpenLookup fcbLookup = iota
	fcbTransferLookup
	fcbSizeLookup
)

func (v *fcbCall) openForFCB(fcb fcbView, lookup fcbLookup) *dosOpen {
	allowAppend := lookup == fcbOpenLookup
	cookie := fcb.u64(fcbCookie)
	if open := v.opens[cookie]; open != nil && (!v.msxdos2 || !allowAppend) {
		drive := fcb.get(fcbDrive) & 0x0f
		if drive == 0 {
			drive = v.guest.DefaultDrive() + 1
		}
		sameDrive := int(drive)-1 == open.drive
		if v.msxdos2 {
			sameDrive = v.sameFCBDrive(int(drive)-1, open)
		}
		// DOS1 transfers use the open file's private FCB fields. The caller
		// can change the name after OPEN or copy the FCB to another address.
		matches := lookup == fcbTransferLookup && v.msxdos1 && !v.msxdos2
		if !matches {
			name, valid := normalizeDOSSpec(v.gen, fcb.name(fcbName), false)
			matches = valid && matchDOSName(open.file.alias, name)
		}
		if sameDrive && matches {
			if v.sameMedium(open) {
				return v.refreshDOS2Open(open)
			}
			if !allowAppend {
				v.failed(diskfs.ErrMediaChanged)
				return nil
			}
		}
	}
	search, ok := v.searchForFCB(fcb)
	if !ok {
		return nil
	}
	file, ok := search.next()
	if !ok && v.msxdos2 && allowAppend {
		if appended, present, err := v.appendSearch(search); err != nil {
			v.failed(err)
			return nil
		} else if present {
			search = appended
			file, ok = search.next()
			if ok {
				fcb.put(fcbDrive, byte(search.drive+1))
			}
		}
	}
	if !ok {
		v.failed(fs.ErrNotExist)
		return nil
	}
	if v.msxdos1 {
		for _, open := range v.opens {
			if open.drive == search.drive && open.physical == v.files.PhysicalDrive(search.drive) &&
				open.file.path == file.path && v.sameMedium(open) {
				fcb.put64(fcbCookie, open.cookie)
				return v.refreshDOS2Open(open)
			}
		}
	}
	return v.newOpen(fcb, search.drive, file, nil, false)
}

func (v *fcbCall) open(fcb fcbView) byte {
	// CP/M's Open File input is the drive/name and requested low extent. Old
	// SEQIO-style FCBs deliberately leave S1, S2 and RC uninitialised because
	// the real BDOS replaces them from the matching directory entry.
	extent := uint32(fcb.get(fcbExtent)) & (1<<v.extentShift() - 1)
	open := v.openForFCB(fcb, fcbOpenLookup)
	if open == nil {
		v.failed(diskfs.ErrNotExist)
		return 0xff
	}
	if !v.msxdos1 {
		fcb.put(fcbDrive, byte(open.drive+1))
	}
	fcb.putName(open.file.alias)
	size := open.file.size
	if v.msxdos1 && size > 0xffffffff {
		return 0xff
	}
	if size > 0xffffffff {
		size = 0xffffffff
	}
	fcb.put32(fcbSize, uint32(size))
	fcb.put16(0x14, 0)
	fcb.put16(0x16, 0)
	if v.msxdos2 {
		fcb.put32(0x14, v.volumeID(open.physical))
	} else if v.msxdos1 {
		fcb.put16(0x14, open.file.date)
		fcb.put16(0x16, open.file.time)
	}
	fcb.put(fcbExtent, byte(extent))
	fcb.put(fcbS1, 0)
	if v.msxdos2 {
		fcb.put(fcbS1, open.file.attr)
	}
	fcb.put(fcbS2, 0)
	fcb.put(fcbRC, extentRecordCount(open.file.size, extent))
	open.active = true
	return 0
}

func extentRecordCount(size uint64, extent uint32) byte {
	base := uint64(extent) << 14
	if size <= base {
		return 0
	}
	remaining := size - base
	if remaining >= 0x4000 {
		return 128
	}
	return byte((remaining + 127) >> 7)
}

func (v *fcbCall) closeFCB(fcb fcbView) byte {
	cookie := fcb.u64(fcbCookie)
	open := v.opens[cookie]
	if cookie == 0 || open == nil {
		return 0xff
	}
	if !v.msxdos1 || v.msxdos2 || open.writable {
		v.updateMSXFCB(fcb, open)
	} // DOS1 read-only CLOSE preserves caller-edited logical FCB metadata.
	var closeErr error
	if open.handle != nil {
		if v.msxdos2 {
			closeErr = open.handle.Sync(v.ctx)
		}
		closeErr = errors.Join(closeErr, open.handle.Close())
	}
	v.failed(closeErr)
	if v.msxdos1 {
		open.handle, open.writable, open.active = nil, false, false
		if closeErr != nil {
			return 0xff
		}
		return 0 // DOS1 CLOSE ensures data; the FCB may still be used afterwards.
	}
	delete(v.opens, cookie)
	fcb.put64(fcbCookie, 0)
	return 0
}

func (v *Engine) ensureHandle(ctx context.Context, open *dosOpen, write bool) error {
	if !v.sameMedium(open) {
		return diskfs.ErrMediaChanged
	}
	if v.msxdos2 && write && open.file.attr&1 != 0 {
		return diskfs.ErrReadOnly
	}
	if open.handle != nil && (!write || open.writable) {
		return nil
	}
	if open.handle != nil {
		if err := open.handle.Close(); err != nil {
			return err
		}
		open.handle = nil
	}
	flags := diskfs.OpenRead
	if write {
		flags |= diskfs.OpenWrite
	}
	handle, err := v.files.Physical().Open(ctx, open.physical, open.file.path, diskfs.OpenOptions{Flags: flags})
	if err != nil {
		return err
	}
	open.handle, open.writable, open.active = handle, write, true
	return nil
}

func (v *fcbCall) fileIO(open *dosOpen, buffer []byte, write bool) (int, error) {
	ctx := v.ctx
	if err := v.ensureHandle(ctx, open, write); err != nil {
		v.failed(err)
		return 0, err
	}
	if write && open.position > open.file.size {
		if err := open.handle.Truncate(ctx, open.position); err != nil {
			v.failed(err)
			return 0, err
		}
		open.file.size = open.position
	}
	var n int
	var err error
	if write {
		n, err = open.handle.WriteAt(buffer, int64(open.position))
		if v.msxdos1 && n > 0 && open.position+uint64(n) > open.file.size {
			open.file.size = open.position + uint64(n)
		}
	} else {
		n, err = open.handle.ReadAt(buffer, int64(open.position))
		if err == io.EOF {
			err = nil
		}
	}
	if v.msxdos2 && (n < 0 || n > len(buffer)) {
		n, err = 0, diskfs.ErrCorrupt
	}
	if err != nil {
		v.failed(err)
		_ = open.handle.Close()
		open.handle = nil
		return n, err
	}
	if write && n != len(buffer) {
		v.failed(io.ErrShortWrite)
		return n, io.ErrShortWrite
	}
	if end := open.position + uint64(n); end > open.file.size {
		open.file.size = end
	}
	if write && n > 0 {
		if err := v.stampDOS2(open); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (v *fcbCall) sequential(fcb fcbView, write bool) byte {
	open := v.openForFCB(fcb, fcbTransferLookup)
	if open == nil {
		return 0xff
	}
	originalExtent := fcb.get(fcbExtent)
	// CP/M can leave CR at 128 after the last record of a full extent.
	// The carry must advance past an odd extent as well as an even one.
	extent := uint64(fcb.get(fcbS2))<<v.extentShift() + uint64(originalExtent)
	position := (extent<<7 + uint64(fcb.get(fcbCR))) << 7
	if !write && position >= open.file.size {
		return 1
	}
	open.position = position
	dma := v.guest.DMA()
	if write {
		buffer, ok := v.guest.ReadBlock(dma, 128)
		if !ok {
			return 0xff
		}
		if n, err := v.fileIO(open, buffer, true); err != nil || n != 128 {
			v.failed(err)
			if v.msxdos1 && (errors.Is(err, diskfs.ErrNoSpace) || errors.Is(err, syscall.ENOSPC)) {
				return 1
			}
			return 0xff
		}
	} else {
		buffer := make([]byte, 128)
		n, err := v.fileIO(open, buffer, false)
		if err != nil {
			return 0xff
		}
		clear(buffer[n:])
		if !v.guest.WriteBlock(dma, buffer) {
			return 0xff
		}
	}
	position += 128
	record := position >> 7
	// CP/M opens the next extent on the following read, not on the
	// successful read of record 127. Sequential writes advance immediately.
	if !v.msxdos1 && !v.msxdos2 && !write && record&0x7f == 0 {
		fcb.put(fcbCR, 0x80)
		record--
	} else {
		fcb.put(fcbCR, byte(record&0x7f))
	}
	record >>= 7
	fcb.put(fcbExtent, byte(record&(1<<v.extentShift()-1)))
	fcb.put(fcbS2, byte(record>>v.extentShift()))
	v.updateMSXFCB(fcb, open)
	// DOS1 record writes leave the caller's RC byte alone.
	if v.msxdos2 || v.msxdos1 && !write {
		fcb.put(fcbRC, extentRecordCount(open.file.size, (uint32(fcb.get(fcbS2))<<v.extentShift())+uint32(fcb.get(fcbExtent))))
	}
	return 0
}

func (v *fcbCall) random(fcb fcbView, write bool) byte {
	if fcb.get(fcbRNov) != 0 && !v.msxdos1 {
		return 6
	}
	open := v.openForFCB(fcb, fcbTransferLookup)
	if open == nil {
		return 1
	}
	record := uint32(fcb.u16(fcbRN))
	if v.msxdos1 {
		record |= uint32(fcb.get(fcbRNov)) << 16
	}
	position := uint64(record) << 7
	fcb.put(fcbCR, byte(record&0x7f))
	record >>= 7
	fcb.put(fcbExtent, byte(record&(1<<v.extentShift()-1)))
	fcb.put(fcbS2, byte(record>>v.extentShift()))
	if !write && position >= open.file.size {
		v.failed(io.EOF)
		if v.msxdos1 {
			return 1
		}
		return 4
	}
	open.position = position
	dma := v.guest.DMA()
	if write {
		buffer, ok := v.guest.ReadBlock(dma, 128)
		if !ok {
			v.failed(ErrFCBDMATransfer)
			return 1
		}
		if n, err := v.fileIO(open, buffer, true); err != nil || n != 128 {
			v.failed(err)
			return 1
		}
	} else {
		buffer := make([]byte, 128)
		n, err := v.fileIO(open, buffer, false)
		if err != nil {
			return 1
		}
		clear(buffer[n:])
		if !v.guest.WriteBlock(dma, buffer) {
			v.failed(ErrFCBDMATransfer)
			return 1
		}
	}
	v.updateMSXFCB(fcb, open)
	// DOS1 record writes leave the caller's RC byte alone.
	if v.msxdos2 || v.msxdos1 && !write {
		fcb.put(fcbRC, extentRecordCount(open.file.size, (uint32(fcb.get(fcbS2))<<v.extentShift())+uint32(fcb.get(fcbExtent))))
	}
	return 0
}

func (v *fcbCall) block(fcb fcbView, records uint16, write, preserveTail bool) int {
	dos1 := v.msxdos1 && !v.msxdos2
	open := v.openForFCB(fcb, fcbTransferLookup)
	if open == nil {
		return -1
	}
	recordSize := uint32(fcb.u16(fcbS2))
	if recordSize == 0 {
		return -1
	}
	record := fcb.u32(fcbRN)
	if recordSize >= 64 {
		record &= 0x00ffffff
	}
	position := uint64(record) * uint64(recordSize)
	size64 := uint64(records) * uint64(recordSize)
	if records == 0 {
		if !write {
			if dos1 && position < uint64(fcb.u32(fcbSize)) {
				return 0
			}
			return -1
		}
		if v.msxdos2 && position > sn.MaxUint32 {
			v.failed(diskfs.ErrNoSpace)
			return -1
		}
		if err := v.ensureHandle(v.ctx, open, true); err != nil {
			v.failed(err)
			return -1
		}
		if err := open.handle.Truncate(v.ctx, position); err != nil {
			v.failed(err)
			return -1
		}
		open.file.size = position
		if err := v.stampDOS2(open); err != nil {
			return -1
		}
		v.updateMSXFCB(fcb, open)
		return 0
	}
	if !write && dos1 {
		// DOS1's public FCB size is the logical EOF, including deliberate
		// caller edits. The host handle retains physical metadata separately.
		// An oversized request can still yield a small result at that EOF.
		logicalEOF := uint64(fcb.u32(fcbSize))
		if position >= logicalEOF {
			return 0
		}
		size64 = min(size64, logicalEOF-position)
	}
	dma := v.guest.DMA()
	if size64 > 0x10000 || v.msxdos2 && (size64 >= 0x10000 || uint64(dma)+size64 > 0x10000) {
		v.failed(ErrFCBDMATransfer)
		return -1
	}
	if write && v.msxdos2 && position+size64 > sn.MaxUint32 {
		v.failed(diskfs.ErrNoSpace)
		return -1
	}
	if !write && !dos1 && position >= open.file.size {
		v.failed(io.EOF)
		return 0
	}
	size := int(size64)
	open.position = position
	if write {
		buffer, ok := v.guest.ReadBlock(dma, size)
		if !ok {
			v.failed(ErrFCBDMATransfer)
			return -1
		}
		n, err := v.fileIO(open, buffer, true)
		if err != nil {
			return -1
		}
		completed := n / int(recordSize)
		putBlockRecord(fcb, recordSize, record+uint32(completed))
		v.updateMSXFCB(fcb, open)
		return completed
	}
	// The physical read stops at logical EOF. Its last record may need zero
	// padding, so allocate complete records without reading beyond that EOF.
	padded := (size64 + uint64(recordSize) - 1) / uint64(recordSize) * uint64(recordSize)
	if padded > 0x10000 {
		v.failed(ErrFCBDMATransfer)
		return -1
	}
	buffer := make([]byte, int(padded))
	n, err := v.fileIO(open, buffer[:size], false)
	if err != nil {
		return -1
	}
	completed := n / int(recordSize)
	if remainder := n % int(recordSize); remainder != 0 {
		completed++
		if !dos1 || !preserveTail {
			clear(buffer[n : completed*int(recordSize)])
		}
	}
	if dos1 && preserveTail {
		buffer = buffer[:n]
	} else {
		buffer = buffer[:completed*int(recordSize)]
	}
	if n == 0 {
		v.failed(io.EOF)
		return 0
	}
	if !v.guest.WriteBlock(dma, buffer) {
		v.failed(ErrFCBDMATransfer)
		return -1
	}
	putBlockRecord(fcb, recordSize, record+uint32(completed))
	return completed
}

// The high byte is outside the random record number when records are at
// least 64 bytes. Updating the position must leave that byte intact.
func putBlockRecord(fcb fcbView, size, record uint32) {
	if size >= 64 {
		fcb.put16(fcbRN, uint16(record))
		fcb.put(fcbRNov, byte(record>>16))
		return
	}
	fcb.put32(fcbRN, record)
}

func visibleDOSName(generator *dos83.Generator, alias dos83.Name) (string, bool) {
	visible, err := generator.Display(alias)
	if err != nil {
		return "", false
	}
	return visible, true
}

func (v *fcbCall) make(fcb fcbView) byte {
	alias, valid := normalizeDOSSpec(v.gen, fcb.name(fcbName), false)
	if !valid {
		return 0xff
	}
	drive, ok := v.driveForFCB(fcb)
	if !ok {
		return 0xff
	}
	replace := false
	var replacePath string
	for _, file := range v.drives[drive].files {
		if file.alias == alias {
			if !v.msxdos1 || file.attr&(1|4|0x10) != 0 {
				return 0xff
			}
			if fcb.get(fcbExtent) != 0 {
				return v.open(fcb)
			}
			replace = true
			replacePath = file.path
		}
	}
	visible, ok := visibleDOSName(v.gen, alias)
	if !ok {
		return 0xff
	}
	flags := diskfs.OpenRead | diskfs.OpenWrite | diskfs.OpenCreate | diskfs.OpenExclusive
	if replace {
		flags = diskfs.OpenRead | diskfs.OpenWrite
	}
	directory, err := v.directory(drive)
	if err != nil {
		v.failed(err)
		return 0xff
	}
	handle, err := v.files.Open(v.ctx, drive, path.Join(directory, visible),
		diskfs.OpenOptions{Flags: flags})
	if err != nil {
		v.failed(err)
		return 0xff
	}
	// Check the actual selected object before revoking FCB capabilities or
	// truncating it. FCB opens themselves are not DOS2 handle registrations.
	if err = v.files.CheckOpen(v.ctx, handle, nil, 0); err != nil {
		v.failed(err)
		_ = handle.Close()
		return 0xff
	}
	if replace {
		if err = v.closeByFile(drive, replacePath); err == nil {
			err = handle.Truncate(v.ctx, 0)
		}
		if err != nil {
			v.failed(err)
			_ = handle.Close()
			return 0xff
		}
	}
	if v.msxdos2 {
		if err := v.stampDOS2(&dosOpen{handle: handle}); err != nil {
			_ = handle.Close()
			return 0xff
		}
	}
	if !v.scanDrive(v.ctx, drive) {
		_ = handle.Close()
		return 0xff
	}
	var file dosFile
	found := false
	for _, candidate := range v.drives[drive].files {
		if candidate.alias == alias {
			file, found = candidate, true
			break
		}
	}
	if !found {
		_ = handle.Close()
		return 0xff
	}
	open := v.newOpen(fcb, drive, file, handle, true)
	if !v.msxdos2 {
		fcb.put(fcbDrive, byte(drive+1))
	}
	fcb.putName(open.file.alias)
	for _, offset := range []uint16{fcbExtent, fcbS1, fcbS2, fcbRC, fcbCR} {
		if v.msxdos2 && (offset == fcbExtent || offset == fcbCR) {
			continue
		}
		fcb.put(offset, 0)
	}
	fcb.put32(fcbSize, 0)
	fcb.put16(0x14, 0)
	fcb.put16(0x16, 0)
	if v.msxdos2 {
		fcb.put(fcbS1, open.file.attr)
		fcb.put32(0x14, v.volumeID(open.physical))
		v.updateMSXFCB(fcb, open)
	}
	return 0
}

func (v *fcbCall) closeByFile(drive int, filePath string) error {
	var result error
	for cookie, open := range v.opens {
		if (open.drive == drive || v.msxdos2) && open.physical == v.files.PhysicalDrive(drive) && open.file.path == filePath {
			if open.handle != nil {
				if v.msxdos2 {
					result = errors.Join(result, open.handle.Sync(v.ctx))
				}
				result = errors.Join(result, open.handle.Close())
			}
			delete(v.opens, cookie)
		}
	}
	return result
}

func (v *fcbCall) delete(fcb fcbView) byte {
	search, ok := v.searchForFCB(fcb)
	if !ok {
		return 0xff
	}
	if v.msxdos1 {
		search.excluded |= 1 | 2
	}
	count := 0
	for {
		file, found := search.next()
		if !found {
			break
		}
		if err := v.files.CheckPathOpen(v.ctx, search.drive, file.path); err != nil {
			v.failed(err)
			continue
		}
		if err := v.closeByFile(search.drive, file.path); v.msxdos1 && err != nil {
			v.failed(err)
			continue
		}
		if err := v.files.Remove(v.ctx, search.drive, file.path, false); err == nil {
			count++
		} else {
			v.failed(err)
		}
	}
	v.scanDrive(v.ctx, search.drive)
	if count == 0 {
		return 0xff
	}
	return 0
}

func (v *fcbCall) rename(fcb fcbView) byte {
	newSpec, valid := normalizeDOSSpec(v.gen, fcb.name(17), true)
	if !valid {
		return 0xff
	}
	search, ok := v.searchForFCB(fcb)
	if !ok {
		return 0xff
	}
	if v.msxdos1 {
		search.excluded |= 2
	}
	count := 0
	for {
		file, found := search.next()
		if !found {
			break
		}
		newAlias := newSpec
		for index, value := range newAlias {
			if value == '?' {
				newAlias[index] = file.alias[index]
			}
		}
		newName, ok := visibleDOSName(v.gen, newAlias)
		if !ok {
			continue
		}
		if err := v.files.CheckPathOpen(v.ctx, search.drive, file.path); err != nil {
			v.failed(err)
			continue
		}
		if err := v.closeByFile(search.drive, file.path); v.msxdos1 && err != nil {
			v.failed(err)
			continue
		}
		err := v.files.Rename(v.ctx, search.drive, file.path, path.Join(path.Dir(file.path), newName))
		if err == nil {
			count++
		} else if v.msxdos1 && errors.Is(err, fs.ErrExist) {
			if !v.msxdos2 {
				count = 0
			}
			if count == 0 {
				v.failed(err)
			}
			break
		} else {
			v.failed(err)
		}
	}
	v.scanDrive(v.ctx, search.drive)
	if count == 0 {
		return 0xff
	}
	return 0
}

func (v *fcbCall) findFirst(fcb fcbView) byte {
	search, ok := v.searchForFCB(fcb)
	if !ok {
		if v.msxdos1 && !v.msxdos2 {
			v.search = dosSearch{}
		}
		return 0xff
	}
	if v.msxdos1 {
		search.excluded = 2 | 4 | 0x10
		if fcb.get(fcbDrive)&0x80 != 0 {
			search.excluded &^= 0x10
			if !v.msxdos2 {
				search.excluded = 0
			}
		}
	}
	v.search = search
	return v.findNext()
}

func (v *fcbCall) findNext() byte {
	if v.search.files != nil && (v.search.physical != v.files.PhysicalDrive(v.search.drive) ||
		v.search.revision != v.files.VolumeRevision(v.search.drive)) {
		v.search = dosSearch{}
		v.failed(diskfs.ErrMediaChanged)
		return 0xff
	}
	file, ok := v.search.next()
	if !ok {
		v.failed(fs.ErrNotExist)
		return 0xff
	}
	return v.putDirectoryEntry(v.search, file)
}

func (v *fcbCall) putDirectoryEntry(search dosSearch, file dosFile) byte {
	if v.format == DirectoryCPM22 {
		var entry [32]byte
		copy(entry[1:12], file.alias[:])
		entry[12] = search.extent
		entry[15] = extentRecordCount(file.size, uint32(search.extent))
		if !v.guest.WriteBlock(v.guest.DMA(), entry[:]) {
			return 0xff
		}
		return 0
	}

	var entry [33]byte
	entry[0] = byte(search.drive + 1)
	copy(entry[1:12], file.alias[:])
	entry[12] = search.extent
	entry[13] = file.attr
	size := file.size
	if size > 0xffffffff {
		size = 0xffffffff
	}
	entry[15] = extentRecordCount(size, uint32(search.extent))
	if v.msxdos1 {
		entry[23], entry[24] = byte(file.time), byte(file.time>>8)
		entry[25], entry[26] = byte(file.date), byte(file.date>>8)
		if file.cluster <= 0xffff {
			entry[27], entry[28] = byte(file.cluster), byte(file.cluster>>8)
		}
	} else {
		entry[27] = 2
	}
	entry[29], entry[30], entry[31], entry[32] =
		byte(size), byte(size>>8), byte(size>>16), byte(size>>24)
	if !v.guest.WriteBlock(v.guest.DMA(), entry[:]) {
		return 0xff
	}
	return 0
}

func (v *fcbCall) fileSize(fcb fcbView) byte {
	open := v.openForFCB(fcb, fcbSizeLookup)
	var records uint64
	overflow := false
	if open != nil {
		records = (open.file.size + 127) >> 7
		limit := uint64(0x1ffff)
		if v.msxdos1 {
			limit = 0xffffff
		}
		if records > limit {
			overflow = v.msxdos1
			records = limit
		}
	}
	fcb.put16(fcbRN, uint16(records))
	fcb.put(fcbRNov, byte(records>>16))
	if v.msxdos1 && (open == nil || overflow) {
		return 0xff
	}
	return 0
}

// MSX adds byte length to the CP/M record fields. DOS1 also stores date/time;
// DOS2 keeps its volume identity instead. Preserve the block record-size word.
func (v *Engine) updateMSXFCB(fcb fcbView, open *dosOpen) {
	if !v.msxdos1 {
		return
	}
	size := open.file.size
	if size > 0xffffffff {
		size = 0xffffffff
	}
	fcb.put32(fcbSize, uint32(size))
	if v.msxdos2 {
		return
	} // 14h..17h is the immutable volume ID, not date/time
	fcb.put16(0x14, open.file.date)
	fcb.put16(0x16, open.file.time)
}

func (v *Engine) setRandom(fcb fcbView) byte {
	record := (uint32(fcb.get(fcbS2))<<v.extentShift()+uint32(fcb.get(fcbExtent)))<<7 + uint32(fcb.get(fcbCR))
	fcb.put16(fcbRN, uint16(record))
	fcb.put(fcbRNov, byte(record>>16))
	return 0
}

// State is a diagnostic snapshot; it contains no host handles or mutable views.
type State struct {
	OpenFiles    int
	SearchActive bool
	CachedDrives []bool
}

// State reports lifecycle state for tests and emulator diagnostics.
func (v *Engine) State() State {
	state := State{
		OpenFiles: len(v.opens), SearchActive: v.search.files != nil,
		CachedDrives: v.files.CachedDrives(),
	}
	return state
}

func (v *fcbCall) fcb(address uint16) fcbView {
	return fcbView{memory: v.guest, address: address}
}

// DriveExists reports whether the corresponding A:-P: node is an assigned directory.
func (v *Engine) DriveExists(drive int) bool {
	return v.defaultCall().scanDrive(v.ctx, drive)
}

// ResetDrive invalidates handles, searches and the DOS 8.3 view for one drive.
func (v *Engine) ResetDrive(drive int) { v.resetDrive(drive) }

// ResetAll invalidates all guest-visible filesystem state.
func (v *Engine) ResetAll() { v.resetAllDrives() }

func (v *Engine) Open(address uint16) byte {
	return v.defaultCall().open(v.defaultCall().fcb(address))
}
func (v *Engine) CloseFCB(address uint16) byte {
	return v.defaultCall().closeFCB(v.defaultCall().fcb(address))
}
func (v *Engine) FindFirst(address uint16) byte {
	return v.defaultCall().findFirst(v.defaultCall().fcb(address))
}
func (v *Engine) FindNext() byte { return v.defaultCall().findNext() }
func (v *Engine) Delete(address uint16) byte {
	return v.defaultCall().delete(v.defaultCall().fcb(address))
}
func (v *Engine) Sequential(address uint16, write bool) byte {
	return v.defaultCall().sequential(v.defaultCall().fcb(address), write)
}
func (v *Engine) Make(address uint16) byte {
	return v.defaultCall().make(v.defaultCall().fcb(address))
}
func (v *Engine) Rename(address uint16) byte {
	return v.defaultCall().rename(v.defaultCall().fcb(address))
}
func (v *Engine) Random(address uint16, write bool) byte {
	return v.defaultCall().random(v.defaultCall().fcb(address), write)
}
func (v *Engine) Block(address uint16, records uint16, write bool) int {
	return v.defaultCall().block(v.defaultCall().fcb(address), records, write, false)
}

// BlockReadPreservingTail is DOS1's CALL5 RDBLK convention: the returned count
// includes the partial final record but its unused bytes remain untouched.
// Disk BASIC/F37D and other personalities retain Block's zero-padding path.
func (v *Engine) BlockReadPreservingTail(address uint16, records uint16) int {
	return v.defaultCall().block(v.defaultCall().fcb(address), records, false, true)
}
func (v *Engine) FileSize(address uint16) byte {
	return v.defaultCall().fileSize(v.defaultCall().fcb(address))
}
func (v *Engine) SetRandom(address uint16) byte {
	return v.setRandom(v.defaultCall().fcb(address))
}

// ExtentRecordCount returns the number of 128-byte records present in an extent.
func ExtentRecordCount(size uint64, extent uint32) byte {
	return extentRecordCount(size, extent)
}

// SetDirectory changes this FCB adapter's host binding within a fixed drive
// root. It preserves open FCB paths and the active search snapshot. A future
// RAM-backed DOS2 adapter resolves its own CWD and calls dosfs directly.
func (v *Engine) SetDirectory(drive int, directory string) error {
	commit, err := v.PrepareDirectory(drive, directory)
	if err == nil {
		commit()
	}
	return err
}

// PrepareDirectory checks a directory on the filesystem without changing the
// current directory. The caller must serialize validation and commit with
// other operations on this drive. The commit itself performs no disk I/O.
func (v *Engine) PrepareDirectory(drive int, directory string) (func(), error) {
	directory, commit, err := v.prepareDirectoryUpdate(drive, directory)
	if err != nil {
		return nil, err
	}
	info, err := v.files.Stat(v.ctx, drive, directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, dosfs.ErrNotDirectory
	}
	return commit, nil
}

// PrepareResolvedDirectory prepares an already verified absolute path for
// publication with a new drive root. It performs no filesystem operations.
func (v *Engine) PrepareResolvedDirectory(drive int, directory string) (func(), error) {
	if directory == "" || directory[0] != '/' {
		return nil, diskfs.ErrInvalidPath
	}
	_, commit, err := v.prepareDirectoryUpdate(drive, directory)
	return commit, err
}

func (v *Engine) prepareDirectoryUpdate(drive int, directory string) (string, func(), error) {
	if v.msxdos2 {
		return "", nil, diskfs.ErrNotSupported
	}
	if drive < 0 || drive >= len(v.drives) {
		return "", nil, diskfs.ErrInvalidArgument
	}
	directory, err := dosfs.Resolve(v.directories[drive], directory)
	if err != nil {
		return "", nil, err
	}
	return directory, func() {
		v.directories[drive] = directory
		v.drives[drive] = dosDrive{}
	}, nil
}

// ResetDirectory selects the root of a configured drive after media exchange,
// including while its position is empty. Open FCBs retain their revision.
func (v *Engine) ResetDirectory(drive int) {
	if drive >= 0 && drive < len(v.directories) {
		v.directories[drive] = "/"
		v.drives[drive] = dosDrive{}
	}
}

// Directory reports the current path inside a configured root.
func (v *Engine) Directory(drive int) (string, bool) {
	if drive < 0 || drive >= len(v.directories) {
		return "", false
	}
	return v.directories[drive], true
}
