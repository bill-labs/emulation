// Package byteport connects independently scheduled machines through completed
// serial characters. Implementations must be concurrency safe and nonblocking.
package byteport

// Faults describe receiver-side observations, not network protocol status.
type Faults uint8

const (
	Parity Faults = 1 << iota
	Framing
	Overrun
	Break
)

// Word may carry a byte, faults without a byte, or both.
type Word struct {
	Data   byte
	Valid  bool
	Faults Faults
}

// Port is borrowed by the machine. Only its owner closes the connection.
// Send reports whether at least one peer accepted the character; it never
// stalls the emulated transmitter. Receive removes one queued observation.
type Port interface {
	Send(Word) bool
	Receive() (Word, bool)
}

// InputNotifier optionally exposes a stable, coalesced receive notification.
// Obtain it before checking Receive: an arrival between the check and a wait
// must remain observable. The consumer must still drain Receive, not infer
// character counts from notifications. No worker may touch the guest CPU.
type InputNotifier interface {
	InputReady() <-chan struct{}
}

// InputWaiter maps local virtual ticks to a borrowed local monotonic source.
// WaitInput reports whether input should be checked again after waiting (or
// observing a ready notification). At equal/late virtual time it returns false
// without blocking. maxTicks bounds one wait independently of the run target.
type InputWaiter interface {
	WaitInput(tick, maxTicks uint64, ready <-chan struct{}) (bool, error)
}

// OutputClock gives the remaining local host lead until an already completed
// character's mapped hand-off deadline. Zero means send immediately. It borrows
// the same local clock anchor as input synchronization, never a remote clock.
type OutputClock interface {
	OutputLead(tick uint64) (uint64, error)
}
