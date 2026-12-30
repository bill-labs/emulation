package z80

const (
	FlagS  byte = 0x80
	FlagZ  byte = 0x40
	Flag5  byte = 0x20
	FlagH  byte = 0x10
	Flag3  byte = 0x08
	FlagPV byte = 0x04
	FlagN  byte = 0x02
	FlagC  byte = 0x01
)

// CPU is one independent Z80. The register layout is explicit in Go while
// preserving the state carried by xzx2026/zcore_shared.h.
type CPU struct {
	// R800 enables only the extended instruction semantics. The machine owns
	// CPU selection and frequency; ordinary Z80 users retain their opcode ABI.
	R800                           bool
	A, F, B, C, D, E, H, L         byte
	A1, F1, B1, C1, D1, E1, H1, L1 byte
	IX, IY, SP, PC                 uint16
	WZ                             uint16 // internal MEMPTR pair (V=low, O=high in zcore)
	I, R, IM, Vector               byte
	IFF1, IFF2, Halted, PendingEI  bool
	Interrupted                    bool
	NMIRequested                   bool
	Cycles                         uint64
	eventOffset                    uint32
	pendingInput                   inputOperation
	instructionTrap                bool
	q                              byte
	qModified                      bool
}

func (c *CPU) Reset() {
	*c = CPU{SP: 0xffff, Vector: 0xff}
}

// EventCycles is the timestamp of a bus event currently being performed by an
// instruction, including a deferred input. At instruction boundaries it is
// identical to Cycles. Devices see the bus timestamp before the CPU commits
// the instruction's total time.
func (c *CPU) EventCycles() uint64 { return c.Cycles + uint64(c.eventOffset) }

func (c *CPU) AF() uint16 { return uint16(c.A)<<8 | uint16(c.F) }
func (c *CPU) BC() uint16 { return uint16(c.B)<<8 | uint16(c.C) }
func (c *CPU) DE() uint16 { return uint16(c.D)<<8 | uint16(c.E) }
func (c *CPU) HL() uint16 { return uint16(c.H)<<8 | uint16(c.L) }

func (c *CPU) setAF(v uint16) { c.A, c.F = byte(v>>8), byte(v) }
func (c *CPU) setBC(v uint16) { c.B, c.C = byte(v>>8), byte(v) }
func (c *CPU) setDE(v uint16) { c.D, c.E = byte(v>>8), byte(v) }
func (c *CPU) setHL(v uint16) { c.H, c.L = byte(v>>8), byte(v) }

func parity(v byte) bool {
	v ^= v >> 4
	v &= 0x0f
	return (0x9669>>v)&1 != 0
}

func sz53(v byte) byte {
	f := v & (FlagS | Flag5 | Flag3)
	if v == 0 {
		f |= FlagZ
	}
	return f
}

// setF records an instruction-visible flag write. Real Zilog Z80s retain the
// result in internal ALU latches conventionally named Q; SCF and CCF expose Q
// through their undocumented F5/F3 results. Loading or exchanging AF does not
// count as an ALU flag write and therefore deliberately bypasses this helper.
func (c *CPU) setF(v byte) {
	c.F = v
	c.qModified = true
}

func (c *CPU) finishFlags() {
	if c.qModified {
		c.q = c.F
	} else {
		c.q = 0
	}
}

func (c *CPU) fetchWord(b Bus) uint16 {
	word := readWord(b, c.PC)
	c.PC += 2
	return word
}

func readWord(b Bus, a uint16) uint16 {
	if words, ok := b.(WordReadBus); ok {
		return words.ReadWord(a)
	}
	return uint16(b.Read(a)) | uint16(b.Read(a+1))<<8
}
func writeWord(b Bus, a, v uint16) {
	b.Write(a, byte(v))
	b.Write(a+1, byte(v>>8))
}

func (c *CPU) push(b Bus, v uint16) { c.SP -= 2; writeWord(b, c.SP, v) }
func (c *CPU) pop(b Bus) uint16     { v := readWord(b, c.SP); c.SP += 2; return v }

// Run executes up to limit instructions, stopping at a trap or HALT. It returns
// the cycles consumed in this call.
func (c *CPU) Run(b Bus, limit int) (int, Trap) {
	start := c.Cycles
	for i := 0; limit <= 0 || i < limit; i++ {
		if c.Halted {
			return int(c.Cycles - start), Trap{}
		}
		tr := c.Step(b)
		if tr.Active() {
			return int(c.Cycles - start), tr
		}
	}
	return int(c.Cycles - start), Trap{}
}

// Step executes exactly one instruction unless the machine raises a trap.
func (c *CPU) Step(b Bus) Trap {
	if c.InputPending() {
		return Trap{Code: TrapInput, PC: c.PC}
	}
	c.eventOffset = 0
	c.instructionTrap = false
	c.qModified = false
	if c.NMIRequested {
		c.NMIRequested = false
		if observer, ok := b.(NonInstructionM1Bus); ok {
			observer.NonInstructionM1(c.PC, NMIAcknowledgeM1)
		}
		c.IFF2, c.IFF1, c.Halted, c.PendingEI = c.IFF1, false, false, false
		c.q = 0
		c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
		c.push(b, c.PC)
		c.PC = 0x0066
		c.Cycles += 11
		return Trap{}
	}
	if c.Interrupted && c.IFF1 && !c.PendingEI {
		c.Interrupted = false
		c.IFF1, c.IFF2, c.Halted = false, false, false
		c.q = 0
		c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
		vector := c.Vector
		if acknowledger, ok := b.(InterruptAcknowledgeBus); ok {
			vector = acknowledger.InterruptAcknowledge()
			c.Vector = vector
		}
		if c.IM == 2 {
			c.push(b, c.PC)
			c.PC = readWord(b, uint16(c.I)<<8|uint16(vector))
			c.Cycles += 19
			return Trap{}
		}
		// In IM 0 the machine supplies an opcode on the interrupt acknowledge
		// cycle. IM 1 supplies RST 38h regardless of the external bus. The
		// acknowledge M1 cycle is two T-states longer than an ordinary opcode
		// fetch, hence the adjustment around the normal decoder.
		opcode := byte(0xff)
		if c.IM == 0 {
			opcode = vector
		}
		c.eventOffset = 2
		cycles, trapCode := c.execute(b, opcode, 0)
		if c.InputPending() {
			c.pendingInput.fromInterrupt = true
			return Trap{Code: TrapInput, PC: c.PC}
		}
		if trapCode != 0 {
			c.eventOffset = 0
			return Trap{Code: trapCode, PC: c.PC}
		}
		c.Cycles += uint64(cycles + 2)
		c.eventOffset = 0
		return Trap{}
	}
	if c.Halted {
		if observer, ok := b.(NonInstructionM1Bus); ok {
			observer.NonInstructionM1(c.PC-1, HaltM1)
		}
		c.Cycles += 4
		return Trap{}
	}
	startR, startPendingEI := c.R, c.PendingEI
	// EI inhibits acceptance through the following instruction. Clear the old
	// inhibition before executing it; another EI below starts a fresh delay.
	c.PendingEI = false
	startPC := c.PC
	op, trapCode := b.Fetch(c.PC)
	if trapCode != 0 {
		c.PendingEI = startPendingEI
		c.eventOffset = 0
		return Trap{Code: trapCode, PC: startPC}
	}
	c.PC++
	c.R = (c.R & 0x80) | ((c.R + 1) & 0x7f)
	cycles, trapCode := c.execute(b, op, 0)
	if c.InputPending() {
		return Trap{Code: TrapInput, PC: c.PC}
	}
	if trapCode != 0 {
		if c.instructionTrap {
			c.eventOffset = 0
			return Trap{Code: trapCode, PC: c.PC}
		}
		// Only another opcode fetch (a prefix byte) can trap after execution
		// starts. Restore precisely the state changed while fetching prefixes.
		c.PC, c.R, c.PendingEI, c.eventOffset = startPC, startR, startPendingEI, 0
		return Trap{Code: trapCode, PC: startPC}
	}
	c.finishFlags()
	c.Cycles += uint64(cycles)
	c.eventOffset = 0
	return Trap{}
}
