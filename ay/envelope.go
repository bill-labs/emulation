package ay

const envelopeDividerTicks = psgCounterTicks

const (
	envelopeHold byte = 1 << iota
	envelopeAlternate
	envelopeAttack
	envelopeContinue
)

// The three channels read one programmable divider and envelope counter.
// Each terminal count changes the YM2149 level. The AY-3-8910 DAC uses
// two terminal counts per level. start is the last divider reload, and
// next is zero after a held shape.
type envelope struct {
	start, next, period uint64
	steps               uint64
	pendingPeriod       uint64
	increment           uint64
	shape               byte
}

func (ay *AY) envelopePeriod(id int) uint64 {
	var value uint32
	if id == 0 {
		value = uint32(ay.registers[11]) | uint32(ay.registers[12])<<8
	} else {
		register := (id - 1) * 2
		value = uint32(ay.bankB[register]) | uint32(ay.bankB[register+1])<<8
	}
	period := nonzeroPeriod(value) * ay.dividerTicks
	if ay.model == AY8930 && !ay.expanded() {
		period *= 2
	}
	return period
}

func (ay *AY) restartEnvelope(id int, tick uint64) {
	period := ay.envelopePeriod(id)
	shape := ay.registers[13] & 15
	if id != 0 {
		shape = ay.bankB[3+id]
	}
	increment := uint64(1)
	if ay.model == AY8930 && !ay.expanded() {
		increment = 2 // four physical envelope bits; the DAC low bit is fixed
	}
	ay.envelopes[id] = envelope{start: tick, next: tick + period, period: period, shape: shape, increment: increment}
}

func (ay *AY) restartEnvelopes(tick uint64) {
	ay.restartEnvelope(0, tick)
	if ay.expanded() {
		ay.restartEnvelope(1, tick)
		ay.restartEnvelope(2, tick)
	}
}

func (ay *AY) setEnvelopePeriod(id int, tick uint64) {
	phase := &ay.envelopes[id]
	period := ay.envelopePeriod(id)
	if ay.model == AY8930 {
		// The AY8930 reloads the period counter at its terminal count.
		phase.advanceEPSG(tick)
		phase.pendingPeriod = period
		return
	}
	phase.setPeriod(tick, period, ay.dividerTicks)
}

func (e *envelope) advance(tick uint64) {
	if e.next == 0 || tick < e.next {
		return
	}
	steps := 1 + (tick-e.next)/e.period
	e.steps += steps * e.increment
	e.start = e.next + (steps-1)*e.period
	e.next = e.start + e.period
	if e.steps >= 32 && (e.shape&envelopeContinue == 0 || e.shape&envelopeHold != 0) {
		e.next = 0
	}
}

func (e *envelope) advanceEPSG(tick uint64) {
	if e.next == 0 || tick < e.next {
		return
	}
	if e.pendingPeriod != 0 {
		e.period = e.pendingPeriod
		e.pendingPeriod = 0
	}
	e.advance(tick)
}

func (e *envelope) setPeriod(tick, period, dividerTicks uint64) {
	e.advance(tick)
	e.period = period
	if e.next != 0 {
		e.next = e.start + period
		if e.next <= tick {
			// The shorter period has already elapsed. Advance on the next
			// divider clock, keeping the current envelope level until then.
			e.next = tick + dividerTicks - (tick-e.start)%dividerTicks
		}
	}
}

func (e *envelope) level() byte {
	rising := e.shape&envelopeAttack != 0
	if e.next == 0 {
		if e.shape&envelopeContinue != 0 && rising != (e.shape&envelopeAlternate != 0) {
			return 31
		}
		return 0
	}
	position := byte(e.steps & 31)
	if e.shape&envelopeAlternate != 0 && e.steps&32 != 0 {
		rising = !rising
	}
	if rising {
		return position
	}
	return 31 - position
}
