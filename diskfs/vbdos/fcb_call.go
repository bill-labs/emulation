// SPDX-License-Identifier: GPL-3.0-or-later

package vbdos

import "go.one-one.info/emulation/diskfs"

// FCBResult carries the guest status and count of completed block records.
// DOS2 also reports the backend cause separately.
type FCBResult struct {
	Status  byte
	Records uint16
	Cause   error
}

// CallDOS1 runs one serialized DOS1 operation using the supplied guest.
// preserveTail selects the CALL 5 behavior for a partial block read.
func (v *Engine) CallDOS1(guest Guest, fn byte, address, records uint16, preserveTail bool) FCBResult {
	if !v.msxdos1 || v.msxdos2 || guest == nil {
		return FCBResult{Status: 0xff, Cause: diskfs.ErrInvalidArgument}
	}
	call := fcbCall{Engine: v, guest: guest, ctx: v.ctx}
	return call.run(fn, address, records, preserveTail)
}

func (v *fcbCall) run(fn byte, address, records uint16, preserveTail bool) (result FCBResult) {
	fcb := v.fcb(address)
	switch fn {
	case 0x0f:
		result.Status = v.open(fcb)
	case 0x10:
		result.Status = v.closeFCB(fcb)
	case 0x11:
		result.Status = v.findFirst(fcb)
	case 0x12:
		result.Status = v.findNext()
	case 0x13:
		result.Status = v.delete(fcb)
	case 0x14, 0x15:
		result.Status = v.sequential(fcb, fn == 0x15)
		if v.msxdos2 && result.Status != 0 {
			result.Status = 1
		}
	case 0x16:
		result.Status = v.make(fcb)
	case 0x17:
		result.Status = v.rename(fcb)
	case 0x21, 0x22, 0x28:
		result.Status = v.random(fcb, fn != 0x21)
	case 0x23:
		if v.msxdos2 {
			result.Status = v.sizeDOS2(fcb)
		} else {
			result.Status = v.fileSize(fcb)
		}
	case 0x24:
		result.Status = v.setRandom(fcb)
	case 0x26, 0x27:
		if v.msxdos2 && fn == 0x27 && records == 0 {
			return result // no changes to RN or DMA
		}
		completed := v.block(fcb, records, fn == 0x26, preserveTail)
		result.Records = uint16(max(0, completed))
		if completed != int(records) {
			result.Status = 1
		}
	default:
		if v.msxdos2 {
			v.failed(diskfs.ErrNotSupported)
		} else {
			result.Status = 0xff
		}
	}
	result.Cause = v.failure
	return result
}
