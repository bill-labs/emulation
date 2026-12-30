package ay

const (
	epsgNoiseSeed  = (1 << noiseBits) - 1
	epsgNoiseCycle = 114681 // orbit of the documented B0 XOR B2 recurrence from reset
)

// AY8930 noise, DS50010C p. 10. Compatibility mode shifts the LFSR at
// PSG/(16*NP) and uses B1. Expanded mode counts PSG/(8*NP) ticks in the
// separate noise value register. The output flip-flop toggles at zero;
// the low byte of the LFSR is masked to reload that counter.
type epsgNoise struct {
	next, period, pendingPeriod uint64
	remaining                   uint64
	state                       uint32
	andMask, orMask             byte
	expanded, high              bool
}

func epsgNoisePeriod(value byte, expanded bool, dividerTicks uint64) uint64 {
	period := nonzeroPeriod(uint32(value)) * dividerTicks
	if !expanded {
		period *= 2
	}
	return period
}

func (n *epsgNoise) reset(tick uint64, register byte, expanded bool, andMask, orMask byte, dividerTicks uint64) {
	period := epsgNoisePeriod(register, expanded, dividerTicks)
	*n = epsgNoise{
		next: tick + period, period: period, remaining: 1,
		state: epsgNoiseSeed, andMask: andMask, orMask: orMask, expanded: expanded,
	}
}

func (n *epsgNoise) nextEdge() uint64 {
	period := n.period
	if n.pendingPeriod != 0 {
		period = n.pendingPeriod
	}
	return n.next + (n.remaining-1)*period
}

func (n *epsgNoise) output() uint32 {
	if !n.expanded {
		return ((n.state >> 1) & 1) * ayNoiseState
	}
	if n.high {
		return ayNoiseState
	}
	return 0
}

func (n *epsgNoise) setPeriod(tick uint64, value byte, dividerTicks uint64) {
	n.advance(tick)
	n.pendingPeriod = epsgNoisePeriod(value, n.expanded, dividerTicks)
}

func (n *epsgNoise) setMasks(tick uint64, andMask, orMask byte) {
	n.advance(tick)
	n.andMask, n.orMask = andMask, orMask
}

func (n *epsgNoise) advance(tick uint64) {
	if tick < n.next {
		return
	}
	if n.pendingPeriod != 0 {
		n.period = n.pendingPeriod
		n.pendingPeriod = 0
	}
	counts := 1 + (tick-n.next)/n.period
	n.next += counts * n.period
	if !n.expanded {
		n.state = shiftEPSGNoise(n.state, counts)
		return
	}
	if counts < n.remaining {
		n.remaining -= counts
		return
	}
	counts -= n.remaining
	n.reload()
	// Masks that produce a constant value are a programmable pulse
	// generator. Skip complete toggles without iterating the base clock
	// or individual LFSR shifts, even across a long muted interval.
	if n.andMask&^n.orMask == 0 {
		toggles := counts / n.remaining
		n.state = shiftEPSGNoise(n.state, toggles)
		if toggles&1 != 0 {
			n.high = !n.high
		}
		counts %= n.remaining
	} else {
		for counts >= n.remaining {
			counts -= n.remaining
			n.reload()
		}
	}
	n.remaining -= counts
}

func (n *epsgNoise) reload() {
	n.high = !n.high
	// Zero requests a new value at the next period clock, not a
	// succession of transitions at the same instant.
	n.remaining = nonzeroPeriod(uint32(byte(n.state)&n.andMask | n.orMask))
	n.state = shiftEPSGNoise(n.state, 1)
}

func shiftEPSGNoise(state uint32, steps uint64) uint32 {
	if steps == 1 {
		feedback := (state ^ (state >> 2)) & 1
		return state>>1 | feedback<<(noiseBits-1)
	}
	// From the documented all-one reset state the B0/B2 recurrence has
	// an orbit of 114681 states. Up to 15 new bits depend only on the
	// previous register, so compatibility mode can advance in bulk.
	for steps %= epsgNoiseCycle; steps != 0; {
		width := min(steps, noiseBits-2)
		mask := (uint32(1) << width) - 1
		feedback := (state ^ (state >> 2)) & mask
		state = state>>width | feedback<<(noiseBits-width)
		steps -= width
	}
	return state
}

func (ay *AY) resetNoise(tick uint64) {
	if ay.model == AY8930 {
		ay.expNoise.reset(tick, ay.registers[6], ay.expanded(), ay.bankB[9], ay.bankB[10], ay.dividerTicks)
	} else {
		ay.noise.reset(tick, ay.registers[6], ay.model, ay.dividerTicks)
	}
}

func (ay *AY) setNoisePeriod(tick uint64, value byte) {
	if ay.model == AY8930 {
		ay.expNoise.setPeriod(tick, value, ay.dividerTicks)
	} else {
		ay.noise.setPeriod(tick, value, ay.dividerTicks)
	}
}

func (ay *AY) renderEPSGNoise(tick uint64, listening []*ayChannel) {
	for start := listening[0].timestamp; start < tick; {
		ay.expNoise.advance(start)
		until := min(tick, ay.expNoise.nextEdge())
		noise := ay.expNoise.output()
		for _, channel := range listening {
			ay.syncChannel(channel, until, noise)
		}
		start = until
	}
}
