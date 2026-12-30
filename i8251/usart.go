// SPDX-License-Identifier: GPL-3.0-or-later
// Package i8251 implements the Intel USART's asynchronous character boundary.
// The caller supplies TxC edges and completed input characters, not host time.
package i8251

import "go.one-one.info/emulation/byteport"

const (
	TxReady      byte = 1
	RxReady      byte = 2
	TxEmpty      byte = 4
	ParityError  byte = 8
	OverrunError byte = 16
	FramingError byte = 32
	BreakDetect  byte = 64
	DSR          byte = 128
)

type USART struct {
	Mode, Command                       byte
	phase                               byte
	syncRemaining                       byte
	status, received, holding, shifting byte
	pending, active                     bool
	remaining                           uint64
	CTS, DSR                            bool // logical asserted levels, not the active-low pin voltage
	Output                              func(byteport.Word)
	Overruns, Cleared                   uint64
}

func New() *USART { u := new(USART); u.Reset(); return u }
func (u *USART) Reset() {
	out, cts, dsr := u.Output, u.CTS, u.DSR
	overruns, cleared := u.Overruns, u.Cleared
	if u.status&RxReady != 0 {
		cleared++
	}
	*u = USART{Output: out, CTS: cts, DSR: dsr, Overruns: overruns, Cleared: cleared}
}
func (u *USART) Factor() uint64 {
	switch u.Mode & 3 {
	case 1:
		return 1
	case 2:
		return 16
	case 3:
		return 64
	}
	return 0
}
func (u *USART) DataBits() int { return 5 + int(u.Mode>>2&3) }
func (u *USART) CharacterClocks() uint64 {
	factor := u.Factor()
	if factor == 0 || u.Mode>>6 == 0 {
		return 0
	}
	half := uint64(2 * (1 + u.DataBits()))
	if u.Mode&0x10 != 0 {
		half += 2
	}
	switch u.Mode >> 6 {
	case 1:
		half += 2
	case 2:
		half += 3
	case 3:
		half += 4
	}
	return (half*factor + 1) / 2
}
func (u *USART) WriteControl(v byte) {
	if u.phase == 0 {
		u.Mode = v
		if v&3 == 0 {
			u.syncRemaining = 2
			if v&0x80 != 0 {
				u.syncRemaining = 1
			}
			u.phase = 1
		} else {
			u.phase = 2
		}
		return
	}
	if u.phase == 1 {
		u.syncRemaining--
		if u.syncRemaining == 0 {
			u.phase = 2
		}
		return
	}
	if v&0x40 != 0 {
		u.Reset()
		return
	}
	if v&0x10 != 0 {
		u.status &^= ParityError | OverrunError | FramingError
	}
	if u.Command&4 != 0 && v&4 == 0 && u.status&RxReady != 0 {
		u.Cleared++
		u.status &^= RxReady
	}
	u.Command = v
}
func (u *USART) Status() byte {
	s := u.status
	if !u.pending {
		s |= TxReady
	}
	if !u.pending && !u.active {
		s |= TxEmpty
	}
	if u.DSR {
		s |= DSR
	}
	return s
}
func (u *USART) WriteData(v byte) {
	// The holding register is one byte. Writing while not ready replaces that
	// register; it does not grow a software FIFO or slow the emulated CPU.
	u.holding = v & byte((1<<u.DataBits())-1)
	u.pending = true
}
func (u *USART) ReadData() byte { u.status &^= RxReady; return u.received }

// TXClocksToEvent reports the next shifter transition, in TxC edges. Zero
// means there is no pending transition. It does not advance the USART.
func (u *USART) TXClocksToEvent() uint64 {
	if u.active {
		return u.remaining
	}
	if u.pending && u.Command&1 != 0 && u.CTS && u.CharacterClocks() != 0 {
		return 1
	}
	return 0
}

func (u *USART) AdvanceTX(edges uint64) {
	for edges > 0 {
		if !u.active {
			if !u.pending || u.Command&1 == 0 || !u.CTS {
				return
			}
			clocks := u.CharacterClocks()
			if clocks == 0 {
				return
			}
			// A holding register moves into the shifter on a TxC edge.
			edges--
			u.shifting = u.holding
			u.pending = false
			u.active = true
			u.remaining = clocks
		}
		if edges < u.remaining {
			u.remaining -= edges
			return
		}
		edges -= u.remaining
		u.active = false
		if u.Output != nil {
			word := byteport.Word{Data: u.shifting, Valid: true}
			if u.Command&8 != 0 {
				word.Data = 0
				word.Faults = byteport.Break | byteport.Framing
			}
			u.Output(word)
		}
		// An already buffered next character starts at the same stop boundary.
		if u.pending && u.Command&1 != 0 && u.CTS {
			clocks := u.CharacterClocks()
			if clocks != 0 {
				u.shifting = u.holding
				u.pending = false
				u.active = true
				u.remaining = clocks
			}
		}
	}
}
func (u *USART) Receive(w byteport.Word) {
	if u.Command&4 == 0 || u.Factor() == 0 {
		return
	}
	// A valid stop, or a high data bit in a damaged frame, proves RxD has
	// returned to MARK. BRKDET follows the line; the error bits stay sticky.
	// Fault-only observations and another BREAK do not imply line recovery.
	if u.status&BreakDetect != 0 && w.Valid && w.Faults&byteport.Break == 0 && (w.Faults&byteport.Framing == 0 || w.Data&byte((1<<u.DataBits())-1) != 0) {
		u.status &^= BreakDetect
	}
	if w.Faults&byteport.Parity != 0 {
		u.status |= ParityError
	}
	if w.Faults&byteport.Framing != 0 {
		u.status |= FramingError
	}
	if w.Faults&byteport.Overrun != 0 {
		u.status |= OverrunError
	}
	if w.Faults&byteport.Break != 0 {
		u.status |= BreakDetect | FramingError
	}
	if !w.Valid {
		return
	}
	if u.status&RxReady != 0 {
		u.status |= OverrunError
		u.Overruns++
	}
	u.received = w.Data & byte((1<<u.DataBits())-1)
	u.status |= RxReady
}
