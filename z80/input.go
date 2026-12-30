package z80

type inputForm uint8

const (
	inputImmediate inputForm = iota + 1
	inputRegister
	inputBlock
)

type inputOperation struct {
	port          uint16
	form          inputForm
	register      uint8
	delta         int8
	repeat        bool
	fromInterrupt bool
}

func (c *CPU) readInput(b Bus, op inputOperation) (byte, bool) {
	if waiter, ok := b.(InputWaitBus); ok && waiter.DeferInput(op.port) {
		c.pendingInput = op
		return 0, false
	}
	return b.In(op.port), true
}

// InputPending reports whether Step stopped at an unfinished port read.
func (c *CPU) InputPending() bool { return c.pendingInput.form != 0 }

// ResumeInput performs the waiting read once and completes the instruction.
// An interrupt raised during the wait is considered on the next Step.
func (c *CPU) ResumeInput(b Bus) {
	op := c.pendingInput
	if op.form == 0 {
		return
	}
	value := b.In(op.port)
	cycles := uint64(c.eventOffset)
	switch op.form {
	case inputImmediate:
		c.A = value
	case inputRegister:
		c.completeRegisterInput(b, int(op.register), value)
	case inputBlock:
		cycles += uint64(c.completeBlockInput(b, op, value))
	}
	if !op.fromInterrupt {
		c.finishFlags()
	}
	c.Cycles += cycles
	c.eventOffset = 0
	c.pendingInput = inputOperation{}
}

func (c *CPU) completeRegisterInput(b Bus, register int, value byte) {
	if register != 6 {
		c.setReg(b, register, 0, nil, value)
	}
	f := (c.F & FlagC) | sz53(value)
	if parity(value) {
		f |= FlagPV
	}
	c.setF(f)
}

func (c *CPU) completeBlockInput(b Bus, op inputOperation, value byte) int {
	c.eventOffset += 3
	b.Write(c.HL(), value)
	c.WZ = op.port + uint16(op.delta)
	c.B--
	f := sz53(c.B)
	portLow := c.C + byte(op.delta)
	sum := uint16(value) + uint16(portLow)
	if sum >= 0x100 {
		f |= FlagC | FlagH
	}
	if parity(byte(sum)&7 ^ c.B) {
		f |= FlagPV
	}
	if value&0x80 != 0 {
		f |= FlagN
	}
	c.setF(f)
	c.setHL(c.HL() + uint16(op.delta))
	if op.repeat && c.B != 0 {
		pcFlags := c.repeatBlock()
		c.setF(blockIORepeatFlags(value, c.B, sum, pcFlags))
		return 8
	}
	return 3
}
