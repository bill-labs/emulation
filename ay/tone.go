package ay

// setTonePeriod changes the comparator threshold without changing the last
// counter reload or the output bit. A threshold already reached is detected
// on the next divider clock, provided another write has not changed it again.
// In particular, toneStart cannot be reconstructed from toneNext-toneLen:
// a shortened period may have moved toneNext to a later divider edge.
func (channel *ayChannel) setTonePeriod(period, dividerTicks uint64) {
	channel.toneLen = period * dividerTicks
	channel.toneNext = channel.toneStart + channel.toneLen
	if channel.toneNext <= channel.timestamp {
		channel.toneNext = channel.timestamp + dividerTicks -
			(channel.timestamp-channel.toneStart)%dividerTicks
	}
}

// advanceTone advances the output flip-flop and counter through tick. The
// constant-period part can be skipped in bulk when the DAC is silent or the
// tone input is bypassed, without losing the free-running oscillator phase.
func (channel *ayChannel) advanceTone(tick uint64) {
	if tick < channel.toneNext {
		return
	}
	edges := uint64(1)
	if tick > channel.toneNext {
		edges += (tick - channel.toneNext) / channel.toneLen
	}
	channel.toneStart = channel.toneNext + (edges-1)*channel.toneLen
	channel.toneNext = channel.toneStart + channel.toneLen
	if edges&1 != 0 {
		channel.flags ^= ayToneState
	}
}

// The AY8930 period counter reloads at the end of the current cycle.
// A duty change applies immediately to the current cycle's phase.
func (channel *ayChannel) setPulsePeriod(period uint64, duty uint8, dividerTicks uint64) {
	period *= 2 * dividerTicks
	if channel.pulsePeriod == 0 {
		channel.toneLen = period
		channel.toneStart = channel.timestamp
	}
	channel.pulsePeriod = period
	channel.pulseDuty = duty
	channel.advancePulse(channel.timestamp)
}

func (channel *ayChannel) advancePulse(tick uint64) {
	cycleEnd := channel.toneStart + channel.toneLen
	if tick >= cycleEnd {
		channel.toneLen = channel.pulsePeriod
		channel.toneStart = cycleEnd + (tick-cycleEnd)/channel.toneLen*channel.toneLen
		cycleEnd = channel.toneStart + channel.toneLen
	}
	fall := channel.toneStart + channel.toneLen*uint64(channel.pulseDuty)/32
	if tick < fall {
		channel.flags |= ayToneState
		channel.toneNext = fall
	} else {
		channel.flags &^= ayToneState
		channel.toneNext = cycleEnd
	}
}
