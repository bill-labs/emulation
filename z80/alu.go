package z80

func (c *CPU) add8(a, v, carry byte) byte {
	r := uint16(a) + uint16(v) + uint16(carry)
	x := byte(r)
	f := sz53(x)
	if (a&0x0f)+(v&0x0f)+carry > 0x0f {
		f |= FlagH
	}
	if (^(a ^ v) & (a ^ x) & 0x80) != 0 {
		f |= FlagPV
	}
	if r > 0xff {
		f |= FlagC
	}
	c.setF(f)
	return x
}

func (c *CPU) sub8(a, v, carry byte) byte {
	r := uint16(a) - uint16(v) - uint16(carry)
	x := byte(r)
	f := sz53(x) | FlagN
	if (a^v^x)&0x10 != 0 {
		f |= FlagH
	}
	if ((a ^ v) & (a ^ x) & 0x80) != 0 {
		f |= FlagPV
	}
	if uint16(a) < uint16(v)+uint16(carry) {
		f |= FlagC
	}
	c.setF(f)
	return x
}

func (c *CPU) inc8(v byte) byte {
	x := v + 1
	f := (c.F & FlagC) | sz53(x)
	if v&0x0f == 0x0f {
		f |= FlagH
	}
	if v == 0x7f {
		f |= FlagPV
	}
	c.setF(f)
	return x
}

func (c *CPU) dec8(v byte) byte {
	x := v - 1
	f := (c.F & FlagC) | sz53(x) | FlagN
	if v&0x0f == 0 {
		f |= FlagH
	}
	if v == 0x80 {
		f |= FlagPV
	}
	c.setF(f)
	return x
}

func (c *CPU) logic(kind int, v byte) {
	switch kind {
	case 4:
		c.A &= v
		c.setF(sz53(c.A) | FlagH)
	case 5:
		c.A ^= v
		c.setF(sz53(c.A))
	case 6:
		c.A |= v
		c.setF(sz53(c.A))
	}
	if parity(c.A) {
		c.setF(c.F | FlagPV)
	}
}

func (c *CPU) alu(kind int, v byte) {
	switch kind {
	case 0:
		c.A = c.add8(c.A, v, 0)
	case 1:
		c.A = c.add8(c.A, v, c.F&FlagC)
	case 2:
		c.A = c.sub8(c.A, v, 0)
	case 3:
		c.A = c.sub8(c.A, v, c.F&FlagC)
	case 4, 5, 6:
		c.logic(kind, v)
	case 7:
		_ = c.sub8(c.A, v, 0)
		c.setF((c.F &^ (Flag5 | Flag3)) | v&(Flag5|Flag3))
	}
}

func (c *CPU) add16(a, v uint16) uint16 {
	c.WZ = a + 1
	r := uint32(a) + uint32(v)
	f := c.F & (FlagS | FlagZ | FlagPV)
	if (a&0x0fff)+(v&0x0fff) > 0x0fff {
		f |= FlagH
	}
	if r > 0xffff {
		f |= FlagC
	}
	f |= byte(r>>8) & (Flag5 | Flag3)
	c.setF(f)
	return uint16(r)
}

func (c *CPU) adc16(a, v uint16, sub bool) uint16 {
	carry := uint32(c.F & FlagC)
	var r uint32
	if sub {
		r = uint32(a) - uint32(v) - carry
	} else {
		r = uint32(a) + uint32(v) + carry
	}
	x := uint16(r)
	f := byte(x>>8) & (FlagS | Flag5 | Flag3)
	if x == 0 {
		f |= FlagZ
	}
	if sub {
		c.WZ = a
		f |= FlagN
		if (a^v^x)&0x1000 != 0 {
			f |= FlagH
		}
		if ((a ^ v) & (a ^ x) & 0x8000) != 0 {
			f |= FlagPV
		}
		if uint32(a) < uint32(v)+carry {
			f |= FlagC
		}
	} else {
		c.WZ = a + 1
		if (a&0x0fff)+(v&0x0fff)+uint16(carry) > 0x0fff {
			f |= FlagH
		}
		if (^(a ^ v) & (a ^ x) & 0x8000) != 0 {
			f |= FlagPV
		}
		if r > 0xffff {
			f |= FlagC
		}
	}
	c.setF(f)
	return x
}

func (c *CPU) condition(n int) bool {
	switch n {
	case 0:
		return c.F&FlagZ == 0
	case 1:
		return c.F&FlagZ != 0
	case 2:
		return c.F&FlagC == 0
	case 3:
		return c.F&FlagC != 0
	case 4:
		return c.F&FlagPV == 0
	case 5:
		return c.F&FlagPV != 0
	case 6:
		return c.F&FlagS == 0
	default:
		return c.F&FlagS != 0
	}
}

// daa is a direct expression of zcore's complete correction table. In
// particular, z80doc exercises input states which valid BCD arithmetic cannot
// produce; real Z80 DAA still applies the digit tests in subtraction mode.
func (c *CPU) daa() {
	oldA, oldF := c.A, c.F
	f := oldF & FlagN

	if oldF&FlagN != 0 {
		low := oldA & 0x0f
		half := byte(0)
		if low < 6 {
			half = FlagH
		}
		if oldF&FlagH != 0 || low > 9 {
			t := uint16(c.A) - 6
			f |= byte(t>>8)&FlagC | half
			c.A = byte(t)
		}
		// zcore keeps only C/H which the original flags permit at this
		// stage; S/Z/5/3/PV are rebuilt from the adjusted accumulator.
		f &= oldF | 0xee
		high := byte(0)
		if oldA > 0x99 {
			high = FlagC
		}
		if oldF&FlagC != 0 || high != 0 {
			c.A -= 0x60
			f |= FlagC
		}
		f |= high
	} else {
		lowOver := byte(0)
		if oldA&0x0f > 9 {
			lowOver = FlagH
		}
		if oldF&FlagH != 0 || lowOver != 0 {
			c.A += 6
			f |= lowOver
		}
		if oldF&FlagC != 0 || oldA > 0x99 {
			c.A += 0x60
			f |= FlagC
		}
	}

	f |= c.A & (FlagS | Flag5 | Flag3)
	if c.A == 0 {
		f |= FlagZ
	}
	if parity(c.A) {
		f |= FlagPV
	}
	c.setF(f)
}
