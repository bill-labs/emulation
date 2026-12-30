// SPDX-License-Identifier: GPL-3.0-or-later

package vbdos

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"go.one-one.info/dos83"
	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/dosfs"
)

const (
	cpmUserDirectory = "/CPMUSERS"
	cpmRecordSize    = 128
)

// CPM22 owns the FCB engines and the directory search of one CP/M BDOS.
// The ROM adapter supplies the selected drive, user and DMA through the ABI.
type CPM22 struct {
	ctx                      context.Context
	files                    *dosfs.Files
	guest                    Guest
	gen                      *dos83.Generator
	areas                    [32]*Engine
	search                   cpmSearch
	Online, Logged, ReadOnly uint16
}

func NewCPM22(ctx context.Context, files *dosfs.Files, guest Guest) (*CPM22, error) {
	gen, err := dos83.New(files.Codepage())
	if err != nil {
		return nil, err
	}
	p := &CPM22{ctx: ctx, files: files, guest: guest, gen: gen}
	for drive := range files.Drives() {
		if files.Available(drive) {
			p.Online |= 1 << drive
		}
	}
	return p, nil
}

// CPM22UserDirectory returns the user area relative to the CP/M drive root.
func CPM22UserDirectory(user byte) string {
	if user == 0 {
		return "/"
	}
	return fmt.Sprintf("%s/U%02d", cpmUserDirectory, user)
}

// EnsureCPM22UserDirectory creates a nonzero user area on first write.
func EnsureCPM22UserDirectory(ctx context.Context, files *dosfs.Files, drive int, root string, user byte) error {
	return ensureCPM22Directory(ctx, files, drive, root, CPM22UserDirectory(user))
}

func ensureCPM22Directory(ctx context.Context, files *dosfs.Files, drive int, root, area string) error {
	if area == "/" {
		return nil
	}
	for _, directory := range []string{cpmUserDirectory, area} {
		if err := files.Mkdir(ctx, drive, path.Join(root, directory), 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

func (p *CPM22) engine(user byte) (*Engine, error) {
	if p.areas[user] != nil {
		return p.areas[user], nil
	}
	dirs := make([]string, p.files.Drives())
	for i := range dirs {
		dirs[i] = CPM22UserDirectory(user)
	}
	engine, err := NewFCB(p.files, p.guest, FCBOptions{Context: p.ctx, Directories: dirs, DirectoryFormat: DirectoryCPM22})
	p.areas[user] = engine
	return engine, err
}

func (p *CPM22) Close() error {
	var result error
	for _, engine := range p.areas {
		if engine != nil {
			result = errors.Join(result, engine.Close())
		}
	}
	return result
}

// HasOpenFiles reports active FCBs across all user areas of a physical drive.
func (p *CPM22) HasOpenFiles(drive int) bool {
	for _, engine := range p.areas {
		if engine != nil && engine.HasOpenFiles(drive) {
			return true
		}
	}
	return false
}

func (p *CPM22) Reset(mask uint16) {
	for drive := range p.files.Drives() {
		if mask&(1<<drive) == 0 {
			continue
		}
		for _, engine := range p.areas {
			if engine != nil {
				engine.ResetDrive(drive)
			}
		}
		_ = p.files.Reset(p.ctx, drive)
	}
	if mask&(1<<p.search.drive) != 0 {
		p.search = cpmSearch{}
	}
	p.ReadOnly &^= mask
	p.Logged &^= mask
}

// Select reports the CP/M login flag for a newly selected disk. The CCP
// uses the flag to look for a pending SUBMIT file after a warm boot.
func (p *CPM22) Select(drive, user byte) byte {
	mask := uint16(1) << drive
	if p.Logged&mask != 0 {
		return 0
	}
	p.Logged |= mask
	entries, err := p.files.ReadDir(p.ctx, int(drive), CPM22UserDirectory(user))
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if !entry.Info.IsDir() && strings.HasPrefix(entry.Name, "$") {
			return 0xff
		}
	}
	return 0
}

func (p *CPM22) Call(fn, user byte, fcb uint16) byte {
	if fn == 0x12 {
		return p.findNext(user)
	}
	if fn == 0x11 {
		p.search = cpmSearch{}
	}
	if fcb > 0xffff-35 {
		return 0xff
	}
	guest := p.guest
	unit := guest.LoadByte(fcb)
	drive := int(unit) - 1
	if unit == 0 || fn == 0x11 && unit == '?' {
		drive = int(guest.DefaultDrive())
	}
	if !p.files.Available(drive) {
		return 0xff
	}
	p.Logged |= 1 << drive
	if fn == 0x11 {
		return p.findFirst(fcb, drive, user, unit == '?')
	}
	switch fn {
	case 0x14, 0x15, 0x21, 0x22, 0x28:
		if guest.DMA() > 0xffff-(cpmRecordSize-1) {
			return 0xff
		}
	}
	engine, err := p.engine(user)
	if err != nil {
		return 0xff
	}
	call := engine.defaultCall()
	f := call.fcb(fcb)
	spec := f.name(fcbName)
	name := spec
	for i := range name {
		name[i] &= 0x7f
	}
	visible, valid := visibleDOSName(p.gen, name)
	if !valid && fn != 0x13 && fn != 0x17 && fn != 0x1e {
		return 0xff
	}
	directory := CPM22UserDirectory(user)
	filename := path.Join(directory, visible)
	if cpmWrites(fn) && (p.ReadOnly&(1<<drive) != 0 || !p.permitsMutation(fn, drive, directory, filename, spec)) {
		return 0xff
	}
	return p.fileCall(call, fn, f, drive, filename, name)
}

func cpmWrites(fn byte) bool {
	switch fn {
	case 0x13, 0x15, 0x16, 0x17, 0x1e, 0x22, 0x28:
		return true
	}
	return false
}

func (p *CPM22) permitsMutation(fn byte, drive int, directory, filename string, spec dos83.Name) bool {
	switch fn {
	case 0x16:
		return ensureCPM22Directory(p.ctx, p.files, drive, "/", directory) == nil
	case 0x13, 0x17, 0x1e:
		entries, err := p.files.ReadDir(p.ctx, drive, directory)
		if err != nil {
			return false
		}
		matched := false
		for _, entry := range entries {
			name, err := p.gen.Parse(entry.Name)
			if err != nil || entry.Info.IsDir() || !cpmMatchName(spec[:], name[:]) {
				continue
			}
			matched = true
			if fn != 0x1e && entry.Info.Attributes&diskfs.AttributeReadOnly != 0 {
				return false
			}
			if fn == 0x1e {
				attrs := entry.Info.Attributes
				for i, flag := range cpmAttributes {
					attrs &^= flag
					if spec[8+i]&0x80 != 0 {
						attrs |= flag
					}
				}
				if err := p.files.SetAttr(p.ctx, drive, path.Join(directory, entry.Name), diskfs.AttrUpdate{Attributes: &attrs}); err != nil {
					return false
				}
			}
		}
		return matched
	}
	info, err := p.files.Stat(p.ctx, drive, filename)
	return err == nil && !info.IsDir() && info.Attributes&diskfs.AttributeReadOnly == 0
}

var cpmAttributes = [...]diskfs.FileAttributes{diskfs.AttributeReadOnly, diskfs.AttributeSystem, diskfs.AttributeArchive}

func cpmPutAttrs(name []byte, attrs diskfs.FileAttributes) {
	for i, flag := range cpmAttributes {
		if attrs&flag != 0 {
			name[8+i] |= 0x80
		}
	}
}

func (p *CPM22) fileCall(call *fcbCall, fn byte, f fcbView, drive int, filename string, name dos83.Name) byte {
	f.putName(name)
	switch fn {
	case 0x0f:
		info, err := p.files.Stat(p.ctx, drive, filename)
		// OPEN searches for a directory entry, which can span multiple
		// logical extents. Even an empty file has its first entry.
		group := uint64(f.get(fcbExtent)&^cpmExtentMask) * 16384
		if err != nil || info.IsDir() || group >= max(1, info.Size) {
			return 0xff
		}
		status := call.open(f)
		if status == 0 {
			f.put(fcbS2, 0x80)
			cpmPutAttrs(name[:], info.Attributes)
			f.putName(name)
		}
		return status
	case 0x10:
		return p.closeFCB(call, f, drive, filename, name)
	case 0x13:
		return call.delete(f)
	case 0x14, 0x15:
		return p.transfer(call, f, fn)
	case 0x16:
		return call.make(f)
	case 0x17:
		for i := uint16(17); i < 28; i++ {
			f.put(i, f.get(i)&0x7f)
		}
		return call.rename(f)
	case 0x1e:
		return 0 // attributes were applied by permitsMutation
	case 0x21, 0x22, 0x28:
		status := p.transfer(call, f, fn)
		if fn == 0x21 && status == 4 {
			if info, err := p.files.Stat(p.ctx, drive, filename); err == nil && uint64(f.u16(fcbRN))/128 == (max(1, info.Size)-1)/16384 {
				return 1 // past EOF within an existing extent
			}
		}
		return status
	case 0x23:
		info, err := p.files.Stat(p.ctx, drive, filename)
		if err != nil || info.IsDir() {
			return 0xff
		}
		records := (min(info.Size, 128*65536) + 127) / 128
		f.put16(fcbRN, uint16(records))
		f.put(fcbRNov, byte(records>>16))
		return 0
	case 0x24:
		s2 := f.get(fcbS2)
		f.put(fcbS2, s2&0x7f)
		status := call.setRandom(f)
		f.put(fcbS2, s2)
		return status
	}
	return 0xff
}

// S2 bit 7 marks an unmodified FCB. It is not part of the extent number.
func (p *CPM22) transfer(call *fcbCall, f fcbView, fn byte) byte {
	flag := f.get(fcbS2) & 0x80
	f.put(fcbS2, f.get(fcbS2)&0x7f)
	write := fn != 0x14 && fn != 0x21
	var status byte
	if fn == 0x14 || fn == 0x15 {
		status = call.sequential(f, write)
	} else {
		status = call.random(f, write)
	}
	if status == 0 {
		if write {
			flag = 0
			if fn == 0x15 && f.get(fcbCR) == 0 {
				flag = 0x80 // the new extent is clean
			}
		}
		if open := call.opens[f.u64(fcbCookie)]; open != nil {
			extent := uint32(f.get(fcbS2))<<5 | uint32(f.get(fcbExtent))
			f.put(fcbRC, extentRecordCount(open.file.size, extent))
		}
	} else if fn == 0x14 && status == 1 && f.get(fcbCR) == 128 {
		// The attempted open of the next extent failed. Leave CR at
		// the boundary and report an empty extent, as on CP/M 2.2.
		extent := (uint32(f.get(fcbS2))<<5 | uint32(f.get(fcbExtent))) + 1
		f.put(fcbExtent, byte(extent&31))
		f.put(fcbS2, byte(extent>>5))
		f.put(fcbRC, 0)
		flag = 0x80
	}
	f.put(fcbS2, f.get(fcbS2)|flag)
	return status
}

func (p *CPM22) closeFCB(call *fcbCall, f fcbView, drive int, filename string, name dos83.Name) byte {
	open := call.opens[f.u64(fcbCookie)]
	if open == nil || f.get(fcbS2)&0x80 != 0 || p.ReadOnly&(1<<drive) != 0 {
		return call.closeFCB(f)
	}
	// CCP consumes the last record of a SUBMIT file by reducing RC and
	// clearing the write flag before CLOSE. Only the final extent can shrink.
	extent := uint64(f.get(fcbS2))<<5 | uint64(f.get(fcbExtent))
	size := extent*16384 + uint64(f.get(fcbRC))*128
	if size < open.file.size && extent == (open.file.size-1)/16384 {
		if open.drive != drive || open.file.alias != name || !p.permitsMutation(0x15, drive, "", filename, name) ||
			call.ensureHandle(p.ctx, open, true) != nil || open.handle.Truncate(p.ctx, size) != nil {
			call.closeFCB(f)
			return 0xff
		}
		open.file.size = size
	}
	return call.closeFCB(f)
}
