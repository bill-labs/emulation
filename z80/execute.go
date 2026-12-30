package z80

// index is 0 for HL, 1 for IX and 2 for IY.
func (c *CPU) pair(index int) uint16 {
	if index == 1 {
		return c.IX
	}
	if index == 2 {
		return c.IY
	}
	return c.HL()
}
func (c *CPU) setPair(index int, v uint16) {
	if index == 1 {
		c.IX = v
	} else if index == 2 {
		c.IY = v
	} else {
		c.setHL(v)
	}
}
func (c *CPU) rp(p, index int) uint16 {
	switch p {
	case 0:
		return c.BC()
	case 1:
		return c.DE()
	case 2:
		return c.pair(index)
	default:
		return c.SP
	}
}
func (c *CPU) setRP(p, index int, v uint16) {
	switch p {
	case 0:
		c.setBC(v)
	case 1:
		c.setDE(v)
	case 2:
		c.setPair(index, v)
	default:
		c.SP = v
	}
}
func (c *CPU) rp2(p, index int) uint16 {
	if p == 3 {
		return c.AF()
	}
	return c.rp(p, index)
}
func (c *CPU) setRP2(p, index int, v uint16) {
	if p == 3 {
		c.setAF(v)
	} else {
		c.setRP(p, index, v)
	}
}

func (c *CPU) indexedAddr(b Bus, index int) uint16 {
	// zcore's hl_idx_addr spends the indexed-addressing eight T-states
	// before the operand access becomes visible to memory/video.
	c.eventOffset += 8
	d := int8(b.Read(c.PC))
	c.PC++
	c.WZ = uint16(int32(c.pair(index)) + int32(d))
	return c.WZ
}

func (c *CPU) reg(b Bus, n, index int, addr *uint16) byte {
	switch n {
	case 0:
		return c.B
	case 1:
		return c.C
	case 2:
		return c.D
	case 3:
		return c.E
	case 4:
		if index == 1 {
			return byte(c.IX >> 8)
		}
		if index == 2 {
			return byte(c.IY >> 8)
		}
		return c.H
	case 5:
		if index == 1 {
			return byte(c.IX)
		}
		if index == 2 {
			return byte(c.IY)
		}
		return c.L
	case 6:
		if addr == nil {
			a := c.pair(index)
			if index != 0 {
				a = c.indexedAddr(b, index)
			}
			addr = &a
		}
		return b.Read(*addr)
	default:
		return c.A
	}
}
func (c *CPU) setReg(b Bus, n, index int, addr *uint16, v byte) {
	switch n {
	case 0:
		c.B = v
	case 1:
		c.C = v
	case 2:
		c.D = v
	case 3:
		c.E = v
	case 4:
		if index == 1 {
			c.IX = c.IX&0xff | uint16(v)<<8
		} else if index == 2 {
			c.IY = c.IY&0xff | uint16(v)<<8
		} else {
			c.H = v
		}
	case 5:
		if index == 1 {
			c.IX = c.IX&0xff00 | uint16(v)
		} else if index == 2 {
			c.IY = c.IY&0xff00 | uint16(v)
		} else {
			c.L = v
		}
	case 6:
		if addr == nil {
			a := c.pair(index)
			if index != 0 {
				a = c.indexedAddr(b, index)
			}
			addr = &a
		}
		b.Write(*addr, v)
	case 7:
		c.A = v
	}
}

func (c *CPU) execute(b Bus, op byte, index int) (int, uint16) {
	if op == 0xdd || op == 0xfd {
		idx := 1
		if op == 0xfd {
			idx = 2
		}
		next, tr := b.Fetch(c.PC)
		if tr != 0 {
			return 0, tr
		}
		c.PC++
		c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
		if next == 0x76 {
			if idx == 2 {
				if bus, ok := b.(ROMTrapBus); ok && bus.ROMTrapAt(c.PC-2) {
					c.instructionTrap = true
					return 0, TrapROMTRAP
				}
			} else {
				marker := uint16(b.Read(c.PC)) | uint16(b.Read(c.PC+1))<<8
				if marker == 0xfc18 {
					c.PC += 2
					c.instructionTrap = true
					return 0, TrapTTRAP
				}
			}
		}
		// xzx2026 charges an ignored/index prefix before executing the
		// following operation, so its bus events occur four T-states later.
		c.eventOffset += 4
		if next == 0xcb {
			d := int8(b.Read(c.PC))
			c.PC++
			cb, tr := b.Fetch(c.PC)
			if tr != 0 {
				return 0, tr
			}
			c.PC++
			c.WZ = uint16(int32(c.pair(idx)) + int32(d))
			return c.executeCB(b, cb, idx, c.WZ, true) + 4, 0
		}
		cy, tr := c.execute(b, next, idx)
		return cy + 4, tr
	}
	if op == 0xcb {
		next, tr := b.Fetch(c.PC)
		if tr != 0 {
			return 0, tr
		}
		c.PC++
		c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
		return c.executeCB(b, next, 0, 0, false), 0
	}
	if op == 0xed {
		next, tr := b.Fetch(c.PC)
		if tr != 0 {
			return 0, tr
		}
		c.PC++
		c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
		return c.executeED(b, next), 0
	}
	x, y, z := int(op>>6), int((op>>3)&7), int(op&7)
	p, q := y>>1, y&1
	memcy := 0
	switch x {
	case 0:
		switch z {
		case 0:
			switch y {
			case 0:
				return 4, 0
			case 1:
				c.A, c.A1 = c.A1, c.A
				c.F, c.F1 = c.F1, c.F
				return 4, 0
			case 2:
				c.B--
				d := int8(b.Read(c.PC))
				c.PC++
				if c.B != 0 {
					c.PC = uint16(int32(c.PC) + int32(d))
					c.WZ = c.PC
					return 13, 0
				}
				return 8, 0
			case 3:
				d := int8(b.Read(c.PC))
				c.PC++
				c.PC = uint16(int32(c.PC) + int32(d))
				c.WZ = c.PC
				return 12, 0
			default:
				d := int8(b.Read(c.PC))
				c.PC++
				if c.condition(y - 4) {
					c.PC = uint16(int32(c.PC) + int32(d))
					c.WZ = c.PC
					return 12, 0
				}
				return 7, 0
			}
		case 1:
			if q == 0 {
				c.setRP(p, index, c.fetchWord(b))
				return 10, 0
			}
			c.setPair(index, c.add16(c.pair(index), c.rp(p, index)))
			return 11, 0
		case 2:
			if q == 0 {
				switch p {
				case 0:
					b.Write(c.BC(), c.A)
					c.WZ = uint16(c.A)<<8 | uint16(c.C+1)
				case 1:
					b.Write(c.DE(), c.A)
					c.WZ = uint16(c.A)<<8 | uint16(c.E+1)
				case 2:
					a := c.fetchWord(b)
					c.WZ = a
					writeWord(b, a, c.pair(index))
				case 3:
					a := c.fetchWord(b)
					c.WZ = uint16(c.A)<<8 | uint16(byte(a+1))
					b.Write(a, c.A)
				}
			} else {
				switch p {
				case 0:
					c.A = b.Read(c.BC())
					c.WZ = c.BC() + 1
				case 1:
					c.A = b.Read(c.DE())
					c.WZ = c.DE() + 1
				case 2:
					a := c.fetchWord(b)
					c.WZ = a
					c.setPair(index, readWord(b, a))
				case 3:
					a := c.fetchWord(b)
					c.WZ = a
					c.A = b.Read(a)
				}
			}
			if p < 2 {
				return 7, 0
			}
			if p == 2 {
				return 16, 0
			}
			// LD (nn),A and LD A,(nn) take 13 T-states.  Treating
			// them like the 16-bit pair transfers made raster loops drift.
			return 13, 0
		case 3:
			v := c.rp(p, index)
			if q == 0 {
				v++
			} else {
				v--
			}
			c.setRP(p, index, v)
			return 6, 0
		case 4:
			var a *uint16
			if y == 6 {
				v := c.pair(index)
				if index != 0 {
					v = c.indexedAddr(b, index)
					memcy = 8
				}
				a = &v
			}
			v := c.reg(b, y, index, a)
			c.setReg(b, y, index, a, c.inc8(v))
			return 4 + memcy + func() int {
				if y == 6 {
					return 7
				}
				return 0
			}(), 0
		case 5:
			var a *uint16
			if y == 6 {
				v := c.pair(index)
				if index != 0 {
					v = c.indexedAddr(b, index)
					memcy = 8
				}
				a = &v
			}
			v := c.reg(b, y, index, a)
			c.setReg(b, y, index, a, c.dec8(v))
			return 4 + memcy + func() int {
				if y == 6 {
					return 7
				}
				return 0
			}(), 0
		case 6:
			var a *uint16
			if y == 6 {
				v := c.pair(index)
				if index != 0 {
					v = c.indexedAddr(b, index)
					memcy = 5
				}
				a = &v
			}
			v := b.Read(c.PC)
			c.PC++
			c.setReg(b, y, index, a, v)
			if y == 6 {
				return 10 + memcy, 0
			}
			return 7, 0
		case 7:
			return c.misc(y), 0
		}
	case 1:
		if y == 6 && z == 6 {
			c.Halted = true
			return 4, 0
		}
		var a *uint16
		if (y == 6 || z == 6) && index != 0 {
			v := c.indexedAddr(b, index)
			a = &v
			memcy = 8
		}
		// DD/FD selects IX/IY halves only when no (IX/IY+d) operand is in
		// the instruction. LD (IY+d),L and LD H,(IX+d) use real L/H.
		sourceIndex, destIndex := index, index
		if index != 0 && (y == 6 || z == 6) {
			if z != 6 {
				sourceIndex = 0
			}
			if y != 6 {
				destIndex = 0
			}
		}
		v := c.reg(b, z, sourceIndex, a)
		c.setReg(b, y, destIndex, a, v)
		if y == 6 || z == 6 {
			return 7 + memcy, 0
		}
		return 4, 0
	case 2:
		var a *uint16
		if z == 6 && index != 0 {
			v := c.indexedAddr(b, index)
			a = &v
			memcy = 8
		}
		v := c.reg(b, z, index, a)
		c.alu(y, v)
		if z == 6 {
			return 7 + memcy, 0
		}
		return 4, 0
	case 3:
		switch z {
		case 0:
			if c.condition(y) {
				c.PC = c.pop(b)
				c.WZ = c.PC
				return 11, 0
			}
			return 5, 0
		case 1:
			if q == 0 {
				c.setRP2(p, index, c.pop(b))
				return 10, 0
			}
			switch p {
			case 0:
				c.PC = c.pop(b)
				c.WZ = c.PC
				return 10, 0
			case 1:
				c.B, c.B1 = c.B1, c.B
				c.C, c.C1 = c.C1, c.C
				c.D, c.D1 = c.D1, c.D
				c.E, c.E1 = c.E1, c.E
				c.H, c.H1 = c.H1, c.H
				c.L, c.L1 = c.L1, c.L
				return 4, 0
			case 2:
				c.PC = c.pair(index)
				return 4, 0
			default:
				c.SP = c.pair(index)
				return 6, 0
			}
		case 2:
			a := c.fetchWord(b)
			c.WZ = a
			if c.condition(y) {
				c.PC = a
			}
			return 10, 0
		case 3:
			switch y {
			case 0:
				c.PC = c.fetchWord(b)
				c.WZ = c.PC
				return 10, 0
			case 2:
				n := b.Read(c.PC)
				c.PC++
				port := uint16(c.A)<<8 | uint16(n)
				c.WZ = uint16(c.A)<<8 | uint16(byte(port+1))
				c.eventOffset += 11
				output(b, port, c.A, OutputImmediate)
				return 11, 0
			case 3:
				n := b.Read(c.PC)
				c.PC++
				port := uint16(c.A)<<8 | uint16(n)
				c.WZ = port + 1
				c.eventOffset += 11
				if value, ready := c.readInput(b, inputOperation{port: port, form: inputImmediate}); ready {
					c.A = value
				}
				return 11, 0
			case 4:
				v := readWord(b, c.SP)
				writeWord(b, c.SP, c.pair(index))
				c.setPair(index, v)
				c.WZ = v
				return 19, 0
			case 5:
				v := c.DE()
				c.setDE(c.HL())
				c.setHL(v)
				return 4, 0
			case 6:
				c.IFF1, c.IFF2 = false, false
				return 4, 0
			case 7:
				c.IFF1, c.IFF2, c.PendingEI = true, true, true
				return 4, 0
			}
		case 4:
			a := c.fetchWord(b)
			c.WZ = a
			if c.condition(y) {
				c.push(b, c.PC)
				c.PC = a
				return 17, 0
			}
			return 10, 0
		case 5:
			if q == 0 {
				c.push(b, c.rp2(p, index))
				return 11, 0
			}
			if p == 0 {
				a := c.fetchWord(b)
				c.WZ = a
				c.push(b, c.PC)
				c.PC = a
				return 17, 0
			}
		case 6:
			v := b.Read(c.PC)
			c.PC++
			c.alu(y, v)
			return 7, 0
		case 7:
			c.push(b, c.PC)
			c.PC = uint16(y * 8)
			return 11, 0
		}
	}
	return 4, 0
}

func (c *CPU) misc(y int) int {
	switch y {
	case 0:
		carry := c.A >> 7
		c.A = c.A<<1 | carry
		c.setF((c.F & (FlagS | FlagZ | FlagPV)) | (c.A & (Flag5 | Flag3)) | carry)
	case 1:
		carry := c.A & 1
		c.A = c.A>>1 | carry<<7
		c.setF((c.F & (FlagS | FlagZ | FlagPV)) | (c.A & (Flag5 | Flag3)) | carry)
	case 2:
		old := c.F & FlagC
		carry := c.A >> 7
		c.A = c.A<<1 | old
		c.setF((c.F & (FlagS | FlagZ | FlagPV)) | c.A&(Flag5|Flag3) | carry)
	case 3:
		old := c.F & FlagC
		carry := c.A & 1
		c.A = c.A>>1 | old<<7
		c.setF((c.F & (FlagS | FlagZ | FlagPV)) | c.A&(Flag5|Flag3) | carry)
	case 4:
		c.daa()
	case 5:
		c.A = ^c.A
		c.setF((c.F & (FlagS | FlagZ | FlagPV | FlagC)) | FlagH | FlagN | (c.A & (Flag5 | Flag3)))
	case 6:
		xy := (c.q ^ c.F) | c.A
		c.setF((c.F & (FlagS | FlagZ | FlagPV)) | FlagC | xy&(Flag5|Flag3))
	case 7:
		old := c.F & FlagC
		xy := (c.q ^ c.F) | c.A
		f := (c.F & (FlagS | FlagZ | FlagPV)) | xy&(Flag5|Flag3)
		if old != 0 {
			f |= FlagH
		} else {
			f |= FlagC
		}
		c.setF(f)
	}
	return 4
}
