package ay

const (
	noiseBits  = 17
	noiseCycle = 1<<noiseBits - 1
)

// R6 controls a five-bit counter clocked at PSG/8. Its terminal count
// toggles the two-phase noise clock (F4 in the AY-3-8910 die schematic).
// The LFSR shifts on every second terminal count, so a period write
// between the two half-cycles must preserve the separate divider phase.
type noiseGenerator struct {
	start, next, period uint64
	halfPhase           uint64 // zero or one terminal count since the last shift
	state               uint32
	invert              uint32
}

func (n *noiseGenerator) reset(tick uint64, register byte, model Model, dividerTicks uint64) {
	period := nonzeroPeriod(uint32(register)) * dividerTicks
	*n = noiseGenerator{start: tick, next: tick + period, period: period, state: 1}
	if model == AY38910 {
		// In the GI die, RESET clears the shift register, and an
		// extra inverter drives NOISE. The all-zero detector injects
		// a one on the first shift to escape the locked state.
		n.state = 0
		n.invert = 1
	}
}

// nextShift is the next observable LFSR edge, not the next counter reload.
// Renderers need not split a DAC interval at the invisible half-cycle.
func (n *noiseGenerator) nextShift() uint64 {
	return n.next + (1-n.halfPhase)*n.period
}

func (n *noiseGenerator) advance(tick uint64) {
	if tick < n.next {
		return
	}
	steps := uint64(1)
	if elapsed := tick - n.next; elapsed >= n.period {
		steps += elapsed / n.period
	}
	n.start = n.next + (steps-1)*n.period
	n.next = n.start + n.period
	// Preserve the half-cycle across arbitrary silent intervals. As before,
	// advance the LFSR by the number of complete shifts in bulk.
	steps += n.halfPhase
	n.halfPhase = steps & 1
	if shifts := steps >> 1; shifts != 0 {
		// The all-zero detector makes the first GI shift equivalent
		// to shifting the seed 1. Subsequent shifts use the polynomial.
		n.state = shiftNoise(max(n.state, 1), shifts)
	}
}

func (n *noiseGenerator) setPeriod(tick uint64, register byte, dividerTicks uint64) {
	n.advance(tick)
	n.period = nonzeroPeriod(uint32(register)) * dividerTicks
	n.next = n.start + n.period
	if n.next <= tick {
		n.next = tick + dividerTicks - (tick-n.start)%dividerTicks
	}
}

func shiftNoise(state uint32, steps uint64) uint32 {
	if steps == 1 {
		feedback := (state ^ (state >> 3)) & 1
		return (state >> 1) | (feedback << (noiseBits - 1))
	}
	// This polynomial returns to the same nonzero state after noiseCycle
	// edges. The next 14 feedback bits need only the current register, so
	// a silent span can be skipped 14 edges at a time.
	for steps %= noiseCycle; steps != 0; {
		width := min(steps, noiseBits-3)
		mask := (uint32(1) << width) - 1
		feedback := (state ^ (state >> 3)) & mask
		state = (state >> width) | (feedback << (noiseBits - width))
		steps -= width
	}
	return state
}
