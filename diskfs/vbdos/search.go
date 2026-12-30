// SPDX-License-Identifier: GPL-3.0-or-later
package vbdos

// FCBSearch is a serialized, operation-local Find First/Next cursor. It borrows
// the engine's filesystem and codepage without changing its guest DMA, FCBs or
// outstanding search. The owner must keep the engine open while using it.
type FCBSearch struct {
	engine *Engine
	memory searchMemory
	first  bool
}

// SearchFCB creates a cursor over the same file views and DOS search rules.
// Pattern contains the drive byte and padded 8.3 name in the engine's OEM codec.
func (v *Engine) SearchFCB(pattern [12]byte, drive byte) (*FCBSearch, error) {
	s := &FCBSearch{first: true}
	s.memory.drive = drive
	copy(s.memory.data[:12], pattern[:])
	var err error
	s.engine, err = NewFCB(v.files, &s.memory, FCBOptions{Context: v.ctx,
		MSXDOS1: v.msxdos1, DirectoryFormat: v.format, Directories: v.directories})
	return s, err
}

// Next runs the existing FCB search and returns the padded OEM filename.
// Calls perform host IO and must run on the filesystem worker.
func (s *FCBSearch) Next() (name [11]byte, ok bool) {
	result := byte(255)
	if s.first {
		s.first = false
		result = s.engine.FindFirst(0)
	} else {
		result = s.engine.FindNext()
	}
	if result == 0 {
		copy(name[:], s.memory.data[37:48])
	}
	return name, result == 0
}

// These bytes belong only to the invocation, never to emulated machine RAM.
// The first 36 bytes are its FCB; the following 33 are its directory record.
type searchMemory struct {
	data  [69]byte
	drive byte
}

func (g *searchMemory) LoadByte(a uint16) byte     { return g.data[a] }
func (g *searchMemory) StoreByte(a uint16, b byte) { g.data[a] = b }
func (g *searchMemory) ReadBlock(a uint16, n int) ([]byte, bool) {
	if n < 0 || int(a)+n > len(g.data) {
		return nil, false
	}
	return append([]byte(nil), g.data[int(a):int(a)+n]...), true
}
func (g *searchMemory) WriteBlock(a uint16, p []byte) bool {
	if int(a)+len(p) > len(g.data) {
		return false
	}
	copy(g.data[int(a):], p)
	return true
}
func (g *searchMemory) DMA() uint16        { return 36 }
func (g *searchMemory) DefaultDrive() byte { return g.drive }

// MutateFCBName dispatches the normal wildcard DELETE or RENAME using a
// private FCB. A BASIC statement can use the rules without touching guest DMA.
func (v *Engine) MutateFCBName(pattern [12]byte, drive byte, target *[12]byte) byte {
	s, err := v.SearchFCB(pattern, drive)
	if err != nil {
		return 0xff
	}
	if target == nil {
		return s.engine.Delete(0)
	}
	copy(s.memory.data[17:], target[1:])
	return s.engine.Rename(0)
}
