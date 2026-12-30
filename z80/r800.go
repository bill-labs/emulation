package z80

// multiplyR800 implements unsigned multiplication, including the measured
// H/L/A byte aliases. The word forms supported by the hardware are BC and SP;
// do not invent mathematical DE/HL forms for its undocumented ED D3/E3 slots.
// The compatibility machine scales its existing instruction clock; these
// instruction costs are not a model of R800 memory/bus waits.
func (c *CPU) multiplyR800(b Bus, op byte) int {
	var product uint32
	var overflow bool
	var cycles int
	switch {
	case op&0xc7 == 0xc1:
		operand := c.A
		if op != 0xf1 {
			operand = c.reg(b, int(op>>3&7), 0, nil)
		} // F1 aliases F9, not (HL)
		product = uint32(c.A) * uint32(operand)
		c.setHL(uint16(product))
		overflow, cycles = product > 255, 14
	case op == 0xc3 || op == 0xf3:
		product = uint32(c.HL()) * uint32(c.rp(int(op>>4&3), 0))
		c.setHL(uint16(product))
		c.D, c.E = byte(product>>24), byte(product>>16)
		overflow, cycles = product > 65535, 36
	default:
		return 0
	}
	f := c.F & FlagH
	if product == 0 {
		f |= FlagZ
	}
	if overflow {
		f |= FlagC
	}
	c.setF(f)
	return cycles
}
