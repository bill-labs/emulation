// Package serialstream preserves character spacing across independently
// scheduled serial endpoints. It has no host clock, socket or UART model.
package serialstream

import (
	"go.one-one.info/emulation/byteport"
	"go.one-one.info/emulation/masterclock"
	sn "go.one-one.info/sn-go"
)

// IdleTicks is the draft protocol's 300 ms silence-to-idle threshold, rounded
// upwards in the exact common reference. Idle is a state, not an indefinitely
// extrapolated remote timeline. It must not carry old delivery lag into a new
// exchange. The receiver still plays this minimum guard after a queued burst.
const IdleTicks = (masterclock.Numerator*3 + masterclock.Denominator*10 - 1) / (masterclock.Denominator * 10)

// Frame is a bounded group of completed characters followed by Pause whole
// character slots. PauseTicks is a standalone exact silence extension.
// Slot is the source character duration in common master
// ticks, not a remote clock reading. A zero Count extends the preceding pause.
// Fault observations are singleton records; they are never payload escapes.
type Frame struct {
	Source     byte
	Count      byte
	Data       [255]byte
	Pause      byte
	PauseTicks uint64 // exact pause extension, used for fractional or long gaps
	Slot       uint64
	Faults     byteport.Faults
	Valid      bool // only used by fault records
	Reset      bool // new source epoch, without a shared wall-clock anchor
}

// Port extends the completed-character interface without changing raw users.
// All operations remain concurrency safe and nonblocking. SendAt receives the
// actual source completion time, before any external output batching.
type Port interface {
	byteport.Port
	SendAt(byteport.Word, uint64, uint64) bool
	ResetOutput() // fresh transmitter, retaining the borrowed connection
	ReceiveFrame() (Frame, bool)
}

// Producer belongs to one source. Emit must consume its argument synchronously.
// Idle is announced before the next data record, once its extent is known.
// This lets receivers start validated data immediately without waiting for a
// burst's trailing silence to expire at the sender.
type Producer struct {
	Source     byte
	last, slot uint64
	started    bool
}

func (p *Producer) Send(w byteport.Word, end, period uint64, emit func(Frame) bool) bool {
	accepted := true
	if !p.started || end < p.last {
		accepted = emit(Frame{Source: p.Source, Reset: true}) && accepted
		p.started = false
	}
	if p.started && end >= p.last && end-p.last > period {
		gap := end - p.last - period
		f := Frame{Source: p.Source, Slot: p.slot}
		if p.slot != 0 && gap%p.slot == 0 && gap/p.slot <= 255 {
			f.Pause = byte(gap / p.slot)
		} else {
			f.PauseTicks = gap
		}
		accepted = emit(f) && accepted
	}

	f := Frame{Source: p.Source, Slot: period, Faults: w.Faults, Valid: w.Valid}
	if w.Valid {
		f.Count = 1
		f.Data[0] = w.Data
	}
	accepted = emit(f) && accepted
	p.last, p.slot, p.started = end, period, true
	return accepted
}

type source struct {
	last, pause uint64
	started     bool
}

// Player runs only on the receiving machine lane. A late character starts at
// its actual service time: it is never replayed in a catch-up burst. Source
// pauses do not reserve the line against other stations. Arbitration belongs
// to the hub topology, never to individual receivers.
type Player struct {
	sources     [256]source
	frame       Frame
	offset      int
	have        bool
	due         uint64
	availableAt uint64
}

func add(a, b uint64) uint64 { return a + min(b, sn.MaxUint64-a) }
func mul(a, b uint64) uint64 {
	if a != 0 && b > sn.MaxUint64/a {
		return sn.MaxUint64
	}
	return a * b
}

// Ready consumes metadata only. A future data record remains staged. now and
// period are in the receiver's common master ticks. period is a fallback for
// unknown-rate data; native records carry the actual source character cadence.
func (p *Player) Ready(now, period uint64, pull func() (Frame, bool)) bool {
	for {
		if !p.have {
			f, ok := pull()
			if !ok {
				p.due = 0
				return false
			}
			p.frame, p.offset, p.have = f, 0, true
			p.availableAt = now
		}
		f := &p.frame
		s := &p.sources[f.Source]
		if f.Reset {
			*s = source{}
			p.have = false
			continue
		}
		if int(f.Count) == p.offset && f.Faults == 0 {
			s.pause = min(IdleTicks, add(s.pause, add(mul(uint64(f.Pause), f.Slot), f.PauseTicks)))
			p.have = false
			continue
		}
		p.due = now
		if s.started {
			p.due = add(s.last, add(s.pause, p.Period(period)))
		}
		return now >= p.due
	}
}

func (p *Player) Receive(now, period uint64, pull func() (Frame, bool)) (byteport.Word, bool) {
	if !p.Ready(now, period, pull) {
		return byteport.Word{}, false
	}
	f := &p.frame
	s := &p.sources[f.Source]
	w := byteport.Word{Faults: f.Faults}
	if f.Faults != 0 {
		w.Valid = f.Valid
		w.Data = f.Data[0]
		p.have = false
		s.pause = min(IdleTicks, add(mul(uint64(f.Pause), f.Slot), f.PauseTicks))
	} else {
		w.Valid = true
		w.Data = f.Data[p.offset]
		p.offset++
		s.pause = 0
	}
	// When input was staged before its deadline, an instruction's overshoot
	// belongs to CPU observation, not to the wire clock of every later byte.
	// Data first observed after the deadline starts at now: no catch-up burst.
	at := now
	if p.availableAt <= p.due {
		at = p.due
	}
	s.last, s.started = at, true
	return w, true
}

// Deadline is meaningful after Ready/Receive found a future observation.
func (p *Player) Deadline() uint64 { return p.due }

// Period is the staged source's completed-character cadence. The native
// stream already describes wire timing; a receiver register change must not
// retime it. Unknown-rate/raw frames retain the receiver's fallback cadence.
func (p *Player) Period(fallback uint64) uint64 {
	if p.frame.Slot != 0 {
		return p.frame.Slot
	}
	return fallback
}

// Queued reports only staged guest observations, excluding timing metadata.
func (p *Player) Queued() int {
	if !p.have {
		return 0
	}
	if p.frame.Faults != 0 {
		return 1
	}
	return int(p.frame.Count) - p.offset
}
