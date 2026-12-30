// SPDX-License-Identifier: GPL-3.0-or-later
package vbdos

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/dosfs"
)

// DOS2 handles and FCBs may modify the same object. Refresh through the actual
// retained handle (or a path for a lazy pseudo-open) before computing EOF.
func (v *fcbCall) refreshDOS2Open(open *dosOpen) *dosOpen {
	if !v.msxdos2 {
		return open
	}
	var info diskfs.Info
	var err error
	if open.handle != nil {
		info, err = open.handle.Stat(v.ctx)
	} else {
		info, err = v.files.Physical().Stat(v.ctx, open.physical, open.file.path)
	}
	if err != nil {
		v.failed(err)
		return nil
	}
	open.file.size = info.Size
	open.file.attr = v.attributes(info)
	open.file.date, open.file.time = 0, 0
	if year := info.ModTime.Year(); year >= 1980 && year <= 2107 {
		open.file.date = uint16(year-1980)<<9 | uint16(info.ModTime.Month())<<5 | uint16(info.ModTime.Day())
		open.file.time = uint16(info.ModTime.Hour())<<11 | uint16(info.ModTime.Minute())<<5 | uint16(info.ModTime.Second()/2)
	}
	return open
}

// DOS2Guest supplies a single serialized call's detached buffers and decoded
// CWDs. The owner reads canonical DOS2 RAM when creating this IO transaction;
// the engine retains neither that RAM nor a second persistent directory list.
type DOS2Guest interface {
	Guest
	Directory(int) (string, error)
	FileTime() time.Time
}

// DOS2AppendGuest supplies a resolved, invocation-local APPEND directory.
// The owner decodes canonical environment/CWD storage before lending IO to
// VBDOS. Bad APPEND syntax is reported only if the primary search has failed.
type DOS2AppendGuest interface {
	AppendDirectory() (drive int, directory string, present bool, err error)
}

// ClearDOS2Search invalidates only the FCB directory continuation. Device
// searches have no filesystem entry and must not resume an earlier disk search.
func (v *Engine) ClearDOS2Search() {
	if v.msxdos2 {
		v.search = dosSearch{}
	}
}

func (v *fcbCall) appendSearch(primary dosSearch) (dosSearch, bool, error) {
	guest, ok := v.guest.(DOS2AppendGuest)
	if !ok {
		return dosSearch{}, false, nil
	}
	drive, directory, present, err := guest.AppendDirectory()
	if err != nil || !present {
		return dosSearch{}, present, err
	}
	if drive < 0 || drive >= len(v.drives) {
		return dosSearch{}, true, diskfs.ErrInvalidArgument
	}
	info, err := v.files.Stat(v.ctx, drive, directory)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, diskfs.ErrNotExist) || err == nil && !info.IsDir() {
		return dosSearch{}, true, dosfs.ErrNotDirectory
	}
	if err != nil {
		return dosSearch{}, true, err
	}
	if !v.scanDirectory(v.ctx, drive, directory) {
		return dosSearch{}, true, v.failure
	}
	// Original 2.20 does not apply the input extent filter to its APPEND
	// lookup. OPEN still preserves the caller's low extent and record fields.
	return dosSearch{drive: drive, spec: primary.spec, files: v.drives[drive].files, excluded: primary.excluded}, true, nil
}

func (v *fcbCall) stampDOS2(open *dosOpen) error {
	if !v.msxdos2 {
		return nil
	}
	when := v.guest.(DOS2Guest).FileTime()
	info, err := open.handle.Stat(v.ctx)
	if err != nil {
		v.failed(err)
		return err
	}
	setter, ok := open.handle.(diskfs.HandleAttrSetter)
	if !ok {
		v.failed(diskfs.ErrNotSupported)
		return diskfs.ErrNotSupported
	}
	attributes := info.Attributes | diskfs.AttributeArchive
	err = setter.SetAttr(v.ctx, diskfs.AttrUpdate{ModTime: &when, Attributes: &attributes})
	if err == nil {
		open.file.attr = v.attributes(info) | 32
		open.file.date = uint16(when.Year()-1980)<<9 | uint16(when.Month())<<5 | uint16(when.Day())
		open.file.time = uint16(when.Hour())<<11 | uint16(when.Minute())<<5 | uint16(when.Second()/2)
	}
	v.failed(err)
	return err
}

func (v *Engine) attributes(info diskfs.Info) byte {
	a := dosAttributes(info)
	if v.msxdos2 && info.Attributes&diskfs.AttributeArchive == 0 {
		a &^= 32
	}
	return a
}

// volumeID identifies this immutable namespace grant, not a physical disk
// serial. Exact root aliases share it; CWD, timestamps and file data do not
// affect it. It is derived, never retained as a second copy of the FCB field.
func (v *Engine) volumeID(drive int) uint32 {
	for first := 0; first < drive; first++ {
		if v.files.Physical().SameRoot(first, drive) {
			drive = first
			break
		}
	}
	return 0x56465300 | uint32(drive+1)
}

func (v *Engine) sameFCBDrive(drive int, open *dosOpen) bool {
	return drive == open.drive || v.files.Physical().SameRoot(v.files.PhysicalDrive(drive), open.physical)
}

func (v *fcbCall) openedDOS2FCB(fcb fcbView) bool {
	open := v.opens[fcb.u64(fcbCookie)]
	if open == nil {
		v.failed(diskfs.ErrCorrupt)
		return false
	}
	drive := int(fcb.get(fcbDrive)) - 1
	if drive == -1 {
		drive = int(v.guest.DefaultDrive())
	}
	name, valid := normalizeDOSSpec(v.gen, fcb.name(fcbName), false)
	if !valid || !v.sameFCBDrive(drive, open) || name != open.file.alias || fcb.u32(0x14) != v.volumeID(open.physical) {
		v.failed(diskfs.ErrCorrupt)
		return false
	}
	return true
}

// FSIZE accepts an unopened FCB. It updates only RN, without manufacturing an
// opened-file cookie or replacing any caller's volume/attribute/size fields.
func (v *fcbCall) sizeDOS2(fcb fcbView) byte {
	search, ok := v.searchForFCB(fcb)
	if !ok {
		return 255
	}
	file, ok := search.next()
	if !ok {
		v.failed(fs.ErrNotExist)
		return 255
	}
	records := (file.size + 127) >> 7
	if records > 0xffffff {
		return 255
	}
	fcb.put16(fcbRN, uint16(records))
	fcb.put(fcbRNov, byte(records>>16))
	return 0
}

// ErrFCBDMATransfer indicates a block or record transfer beyond guest RAM.
var ErrFCBDMATransfer = errors.New("FCB transfer exceeds guest DMA range")

// FlushDOS2 ensures actual FCB IO capabilities without closing them, clearing
// searches or changing record positions. DOS2 FCB writes already apply their
// captured guest RTC timestamp. This operation needs no live guest memory.
func (v *Engine) FlushDOS2(ctx context.Context, drive int) error {
	if !v.msxdos2 || ctx == nil || drive < -1 || drive >= len(v.drives) {
		return diskfs.ErrInvalidArgument
	}
	for _, open := range v.opens {
		if open.handle != nil && (drive == -1 || open.physical == v.files.PhysicalDrive(drive)) {
			if err := open.handle.Sync(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *fcbCall) failed(err error) {
	if v.msxdos2 && err != nil && v.failure == nil {
		v.failure = err
	}
}

func (v *Engine) extentShift() uint {
	if v.msxdos2 {
		return 8
	}
	return 5
}

func (v *fcbCall) directory(drive int) (string, error) {
	if v.msxdos2 {
		g, ok := v.guest.(DOS2Guest)
		if !ok {
			return "", diskfs.ErrInvalidArgument
		}
		return g.Directory(drive)
	}
	return v.directories[drive], nil
}

// CallDOS2 runs one serialized DOS2 operation using the supplied guest and
// context. Cause reports the backend error separately from the legacy status.
func (v *Engine) CallDOS2(ctx context.Context, guest DOS2Guest, fn byte, address, records uint16) FCBResult {
	if !v.msxdos2 || ctx == nil || guest == nil {
		return FCBResult{Cause: diskfs.ErrInvalidArgument}
	}
	call := fcbCall{Engine: v, guest: guest, ctx: ctx}
	switch fn {
	case 0x10, 0x14, 0x15, 0x21, 0x22, 0x26, 0x27, 0x28:
		if !call.openedDOS2FCB(call.fcb(address)) {
			status := byte(1)
			if fn == 0x10 {
				status = 255
			}
			return FCBResult{Status: status, Cause: call.failure}
		}
	}
	return call.run(fn, address, records, false)
}
