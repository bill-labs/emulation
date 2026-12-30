package z80

func (c *CPU) executeCB(b Bus, op byte, index int, address uint16, indexed bool) int {
	x, y, z := int(op>>6), int((op>>3)&7), int(op&7)
	var addr *uint16
	if indexed {
		addr = &address
	} else if z == 6 {
		a := c.HL()
		addr = &a
	}
	var v byte
	if indexed {
		// In DD/FD CB d op the low register field is a second destination,
		// never the source. Every operation reads (IX/IY+d), including the
		// undocumented register forms of rotate/shift, BIT, RES and SET.
		v = b.Read(address)
	} else {
		v = c.reg(b, z, index, addr)
	}
	switch x {
	case 0:
		var out, carry byte
		switch y {
		case 0:
			carry = v >> 7
			out = v<<1 | carry
		case 1:
			carry = v & 1
			out = v>>1 | carry<<7
		case 2:
			carry = v >> 7
			out = v<<1 | c.F&FlagC
		case 3:
			carry = v & 1
			out = v>>1 | (c.F&FlagC)<<7
		case 4:
			carry = v >> 7
			out = v << 1
		case 5:
			carry = v & 1
			out = v>>1 | v&0x80
		case 6:
			carry = v >> 7
			out = v << 1
			if !c.R800 {
				out |= 1
			}
		case 7:
			carry = v & 1
			out = v >> 1
		}
		f := sz53(out) | carry
		if parity(out) {
			f |= FlagPV
		}
		c.setF(f)
		if indexed {
			// zcore performs the indexed CB write after its 15-T-state
			// memory phase (plus the already charged DD/FD prefix).
			c.eventOffset += 15
			b.Write(address, out)
			if z != 6 {
				c.setReg(b, z, 0, nil, out)
			}
		} else {
			if z == 6 {
				c.eventOffset += 15
			}
			c.setReg(b, z, index, addr, out)
		}
	case 1:
		f := (c.F & FlagC) | FlagH
		if v&(1<<y) == 0 {
			f |= FlagZ | FlagPV
		}
		if y == 7 && v&0x80 != 0 {
			f |= FlagS
		}
		if indexed || z == 6 {
			f |= byte(c.WZ>>8) & (Flag5 | Flag3)
		} else {
			f |= v & (Flag5 | Flag3)
		}
		c.setF(f)
	case 2:
		out := v &^ (1 << y)
		if indexed {
			c.eventOffset += 15
			b.Write(address, out)
			if z != 6 {
				c.setReg(b, z, 0, nil, out)
			}
		} else {
			if z == 6 {
				c.eventOffset += 15
			}
			c.setReg(b, z, index, addr, out)
		}
	case 3:
		out := v | (1 << y)
		if indexed {
			c.eventOffset += 15
			b.Write(address, out)
			if z != 6 {
				c.setReg(b, z, 0, nil, out)
			}
		} else {
			if z == 6 {
				c.eventOffset += 15
			}
			c.setReg(b, z, index, addr, out)
		}
	}
	if indexed {
		if x == 1 {
			return 16
		}
		return 19
	}
	if z == 6 {
		if x == 1 {
			return 12
		}
		return 15
	}
	return 8
}

func (c *CPU) executeED(b Bus, op byte) int {
	if c.R800 {
		if cycles := c.multiplyR800(b, op); cycles != 0 {
			return cycles
		}
	}
	x, y, z := int(op>>6), int((op>>3)&7), int(op&7)
	p, q := y>>1, y&1
	if x == 1 {
		switch z {
		case 0:
			port := c.BC()
			c.WZ = port + 1
			c.eventOffset += 12
			if value, ready := c.readInput(b, inputOperation{port: port, form: inputRegister, register: uint8(y)}); ready {
				c.completeRegisterInput(b, y, value)
			}
			return 12
		case 1:
			v := byte(0)
			if y != 6 {
				v = c.reg(b, y, 0, nil)
			}
			c.WZ = c.BC() + 1
			c.eventOffset += 12
			output(b, c.BC(), v, OutputRegister)
			return 12
		case 2:
			v := c.rp(p, 0)
			if q == 0 {
				c.setHL(c.adc16(c.HL(), v, true))
			} else {
				c.setHL(c.adc16(c.HL(), v, false))
			}
			return 15
		case 3:
			a := c.fetchWord(b)
			c.WZ = a + 1
			if q == 0 {
				writeWord(b, a, c.rp(p, 0))
			} else {
				c.setRP(p, 0, readWord(b, a))
			}
			return 20
		case 4:
			c.A = c.sub8(0, c.A, 0)
			return 8
		case 5:
			c.PC = c.pop(b)
			c.WZ = c.PC
			c.IFF1 = c.IFF2
			return 14
		case 6:
			switch y {
			case 0, 1, 4, 5:
				c.IM = 0
			case 2, 6:
				c.IM = 1
			case 3, 7:
				c.IM = 2
			}
			return 8
		case 7:
			switch y {
			case 0:
				c.I = c.A
				return 9
			case 1:
				c.R = c.A
				return 9
			case 2:
				c.A = c.I
				f := (c.F & FlagC) | sz53(c.A)
				if c.IFF2 {
					f |= FlagPV
				}
				c.setF(f)
				return 9
			case 3:
				c.A = c.R
				f := (c.F & FlagC) | sz53(c.A)
				if c.IFF2 {
					f |= FlagPV
				}
				c.setF(f)
				return 9
			case 4:
				addr := c.HL()
				c.WZ = addr + 1
				m := b.Read(addr)
				b.Write(addr, m>>4|c.A<<4)
				c.A = c.A&0xf0 | m&0x0f
				f := (c.F & FlagC) | sz53(c.A)
				if parity(c.A) {
					f |= FlagPV
				}
				c.setF(f)
				return 18
			case 5:
				addr := c.HL()
				c.WZ = addr + 1
				m := b.Read(addr)
				b.Write(addr, m<<4|c.A&0x0f)
				c.A = c.A&0xf0 | m>>4
				f := (c.F & FlagC) | sz53(c.A)
				if parity(c.A) {
					f |= FlagPV
				}
				c.setF(f)
				return 18
			default:
				return 8
			}
		}
	}
	if x == 2 && y >= 4 {
		return c.block(b, y, z)
	}
	return 8
}

func (c *CPU) block(b Bus, y, z int) int {
	dec := y&1 != 0
	repeat := y >= 6
	delta := uint16(1)
	signedDelta := int16(1)
	if dec {
		delta = 0xffff
		signedDelta = -1
	}
	switch z {
	case 0: // LDI/LDD/LDIR/LDDR
		v := b.Read(c.HL())
		b.Write(c.DE(), v)
		c.setBC(c.BC() - 1)
		c.setHL(c.HL() + delta)
		c.setDE(c.DE() + delta)
		f := c.F & (FlagS | FlagZ | FlagC)
		sum := c.A + v
		f |= sum&Flag3 | (sum << 4 & Flag5)
		if c.BC() != 0 {
			f |= FlagPV
		}
		c.setF(f)
		if repeat && c.BC() != 0 {
			pcFlags := c.repeatBlock()
			c.setF(c.F&^(Flag5|Flag3) | pcFlags)
			return 21
		}
		return 16
	case 1: // CPI/CPD/CPIR/CPDR
		v := b.Read(c.HL())
		c.setBC(c.BC() - 1)
		c.setHL(c.HL() + delta)
		c.WZ = uint16(int32(c.WZ) + int32(signedDelta))
		oldc := c.F & FlagC
		_ = c.sub8(c.A, v, 0)
		adjusted := c.A - v - ((c.F >> 4) & 1)
		c.setF((c.F &^ (Flag5 | Flag3 | FlagC | FlagPV)) |
			adjusted&Flag3 | (adjusted << 4 & Flag5) | oldc)
		if c.BC() != 0 {
			c.setF(c.F | FlagPV)
		}
		if repeat && c.BC() != 0 && c.F&FlagZ == 0 {
			pcFlags := c.repeatBlock()
			c.setF(c.F&^(Flag5|Flag3) | pcFlags)
			return 21
		}
		return 16
	case 2: // INI/IND/INIR/INDR
		oldBC := c.BC()
		// 4 + 5 T for the opcode fetches, then 4 T for I/O and 3 T
		// for the memory write. A repeat adds five T after the transfer.
		c.eventOffset += 13
		input := inputOperation{port: oldBC, form: inputBlock, delta: int8(signedDelta), repeat: repeat}
		if value, ready := c.readInput(b, input); ready {
			return 13 + c.completeBlockInput(b, input, value)
		}
		return 0
	case 3: // OUTI/OUTD/OTIR/OTDR
		// Memory is read before I/O: 4 + 5 T for the fetches, 3 T
		// for the memory read and 4 T for the port write.
		c.eventOffset += 12
		v := b.Read(c.HL())
		c.B--
		c.eventOffset += 4
		output(b, c.BC(), v, OutputBlock)
		c.WZ = uint16(int32(c.BC()) + int32(signedDelta))
		c.setHL(c.HL() + delta)
		f := sz53(c.B)
		sum := uint16(v) + uint16(c.L)
		if sum >= 0x100 {
			f |= FlagC | FlagH
		}
		if parity(byte(sum)&7 ^ c.B) {
			f |= FlagPV
		}
		if v&0x80 != 0 {
			f |= FlagN
		}
		c.setF(f)
		if repeat && c.B != 0 {
			pcFlags := c.repeatBlock()
			c.setF(blockIORepeatFlags(v, c.B, sum, pcFlags))
			return 21
		}
		return 16
	default:
		return 8
	}
}

// repeatBlock models the extra five-T-state M-cycle used by all repeating
// block instructions. Besides rewinding PC, real Zilog NMOS parts expose bits
// 13 and 11 of the instruction address through F5 and F3 and leave WZ pointing
// at the second opcode byte.
func (c *CPU) repeatBlock() byte {
	c.PC -= 2
	c.WZ = c.PC + 1
	return byte(c.PC>>8) & (Flag5 | Flag3)
}

// blockIORepeatFlags applies the additional flag fold performed by the repeat
// M-cycle of INIR/INDR/OTIR/OTDR. counter is B after its decrement and sum is
// the same nine-bit intermediate used by the underlying INI/IND/OUTI/OUTD.
func blockIORepeatFlags(value, counter byte, sum uint16, pcFlags byte) byte {
	f := counter&FlagS | pcFlags
	n := value&0x80 != 0
	if n {
		f |= FlagN
	}
	p := byte(sum)&7 ^ counter
	if sum >= 0x100 {
		f |= FlagC
		if n {
			if counter&0x0f == 0 {
				f |= FlagH
			}
			p ^= (counter - 1) & 7
		} else {
			if counter&0x0f == 0x0f {
				f |= FlagH
			}
			p ^= (counter + 1) & 7
		}
	} else {
		p ^= counter & 7
	}
	if parity(p) {
		f |= FlagPV
	}
	return f
}
