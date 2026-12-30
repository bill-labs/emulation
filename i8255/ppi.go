// SPDX-License-Identifier: GPL-3.0-or-later
package i8255

const (
	PPIPortA byte = iota
	PPIPortB
	PPIPortC
)

// PPI is the common mode-0 data path of an 8255A. Mode words for
// strobed modes are retained; peripheral boards own their handshake wiring.
type PPI struct {
	Control byte
	output  [3]byte
}

func NewPPI() *PPI {
	p := &PPI{}
	p.Reset()
	return p
}

func (p *PPI) Reset() {
	p.Control = 0x9b // mode 0, all ports input
	p.output = [3]byte{}
}

func (p *PPI) PortAInput() bool     { return p.Control&0x10 != 0 }
func (p *PPI) PortBInput() bool     { return p.Control&0x02 != 0 }
func (p *PPI) PortCHighInput() bool { return p.Control&0x08 != 0 }
func (p *PPI) PortCLowInput() bool  { return p.Control&0x01 != 0 }

// Read combines the external input pins with the output latch according to
// the installed direction word. Port C has a separate direction per nibble.
func (p *PPI) Read(port byte, input byte) byte {
	switch port {
	case PPIPortA:
		if p.PortAInput() {
			return input
		}
		return p.output[PPIPortA]
	case PPIPortB:
		if p.PortBInput() {
			return input
		}
		return p.output[PPIPortB]
	case PPIPortC:
		high, low := p.output[PPIPortC]&0xf0, p.output[PPIPortC]&0x0f
		if p.PortCHighInput() {
			high = input & 0xf0
		}
		if p.PortCLowInput() {
			low = input & 0x0f
		}
		return high | low
	default:
		return 0xff
	}
}

// Write always reaches the latch. Direction decides whether the pins move.
func (p *PPI) Write(port byte, value byte) {
	if port <= PPIPortC {
		p.output[port] = value
	}
}

// WriteControl performs either a mode set or the bit set/reset operation.
func (p *PPI) WriteControl(value byte) {
	if value&0x80 != 0 {
		p.Control = value
		p.output = [3]byte{}
		return
	}
	mask := byte(1) << ((value >> 1) & 7)
	if value&1 != 0 {
		p.output[PPIPortC] |= mask
	} else {
		p.output[PPIPortC] &^= mask
	}
}

func (p *PPI) Output(port byte) byte {
	if port > PPIPortC {
		return 0xff
	}
	return p.output[port]
}
