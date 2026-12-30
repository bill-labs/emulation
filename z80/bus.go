// Package z80 implements the Z80 core ported from xzx2026/zcore.
package z80

// The xzx instruction-stream service opcodes are part of the inherited core
// contract. TTRAP carries two little-endian uint32 values after its marker;
// ROMTRAP carries no payload and is identified by its address.
const (
	TrapTTRAP   uint16 = 3      // DD 76 18 FC category:u32 function:u32
	TrapROMTRAP uint16 = 4      // FD 76 at an enabled entry
	TrapInput   uint16 = 0xffff // pending IN, completed with CPU.ResumeInput
)

// Trap stops the CPU. TrapInput stops at the port cycle; other traps stop at
// an instruction boundary. Zero is reserved for the no-trap value.
type Trap struct {
	Code uint16
	PC   uint16
}

// Active reports whether the value describes a raised trap. The zero value is
// deliberately the no-trap sentinel, so passing traps across the hot CPU/bus
// boundary never requires allocating an object in the heap.
func (t Trap) Active() bool { return t.Code != 0 }

// Bus is the complete machine contract visible to the CPU. Fetch is deliberately
// distinct from Read so ROM hooks observe only instruction fetches.
type Bus interface {
	Fetch(addr uint16) (opcode byte, trapCode uint16)
	Read(addr uint16) byte
	Write(addr uint16, value byte)
	In(port uint16) byte
	Out(port uint16, value byte)
}

// InputWaitBus can defer an input at its bus timestamp. The CPU retains the
// decoded instruction and calls Bus.In once when the owner resumes it.
type InputWaitBus interface {
	DeferInput(port uint16) bool
}

// ROMTrapBus opts in to FD 76 at a registered instruction address.
// The CPU calls it only after fetching the two opcode bytes. An unclaimed
// instruction executes as an indexed HALT.
type ROMTrapBus interface {
	ROMTrapAt(address uint16) bool
}

// WordReadBus can read two consecutive data bytes at once. The result and
// side effects must match reading addr and addr+1 in that order, including
// wraparound at FFFFh. Opcode fetches continue to use Bus.Fetch.
type WordReadBus interface {
	ReadWord(addr uint16) uint16
}

// OutputForm identifies the architectural instruction family which completed
// a port write. Most devices depend only on the port and value and continue to
// implement Bus.Out. Machines which decode the instruction form may implement
// FormAwareOutputBus as an optional extension.
type OutputForm uint8

const (
	OutputImmediate OutputForm = iota // OUT (n),A
	OutputRegister                    // OUT (C),r and undocumented OUT (C),0
	OutputBlock                       // OUTI, OUTD, OTIR and OTDR
)

// FormAwareOutputBus receives exactly one callback instead of Bus.Out for each
// completed output instruction. The optional seam keeps ordinary buses small
// while exposing real bus-cycle identity without machine-specific CPU state.
type FormAwareOutputBus interface {
	OutForm(port uint16, value byte, form OutputForm)
}

// InterruptAcknowledgeBus observes the Z80 interrupt-acknowledge bus cycle and
// supplies its data byte. Machines with a latched interrupt controller use the
// callback to clear exactly the accepted source. Other buses keep using
// CPU.Vector and need not implement this optional interface.
type InterruptAcknowledgeBus interface {
	InterruptAcknowledge() byte
}

// NonInstructionM1Bus observes memory M1 cycles which do not execute an
// instruction: HALT refresh fetches and the NMI dummy fetch. No opcode or
// firmware trap is consumed. Boards without read-qualified logic omit it.
type NonInstructionM1Bus interface {
	NonInstructionM1(address uint16, kind NonInstructionM1Kind)
}

type NonInstructionM1Kind uint8

const (
	HaltM1 NonInstructionM1Kind = iota
	NMIAcknowledgeM1
)

func output(b Bus, port uint16, value byte, form OutputForm) {
	if aware, ok := b.(FormAwareOutputBus); ok {
		aware.OutForm(port, value, form)
		return
	}
	b.Out(port, value)
}
