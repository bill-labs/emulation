package ay

import sn "go.one-one.info/sn-go"

// A switchable PSG measures oscillator time in 1/175 of a nominal master
// tick. Each elapsed master tick advances the oscillator by 175 or 176 of
// those units (1,789,772.727... Hz or 1,800,000 Hz). Both rates are exact.
const (
	nominalClockStep = 175
	fastClockStep    = 176

	// A common output phase denominator for ordinary and switchable PSGs.
	// The phase advances by rate*11*2800 per ordinary master tick, or by
	// rate*176 (nominal) / rate*175 (fast) per local oscillator tick.
	samplePhaseScale = nominalClockStep * fastClockStep / ClockDenominator
	sampleUnit       = ClockNumerator * samplePhaseScale
)

type clockDomain struct {
	masterOrigin, localOrigin uint64
	step                      uint64
}

// NewAYWithSwitchableClock models a PSG whose effective clock can switch
// between the nominal MSX rate and 1.8 MHz. Public timestamps still use the
// canonical master clock, and all PCM outputs share its sample grid.
func NewAYWithSwitchableClock(model Model, fast bool) *AY {
	ay := NewAYWithModel(model)
	ay.dividerTicks *= nominalClockStep
	ay.clock = &clockDomain{step: nominalClockStep}
	if fast {
		ay.clock.step = fastClockStep
	}
	return ay
}

// SetClock1800kHz selects the effective PSG clock at tick. The divider,
// envelope, noise and PCM filter phases survive the change. It returns false
// for a chip constructed without a switchable clock.
func (ay *AY) SetClock1800kHz(fast bool, tick uint64) bool {
	if ay.clock == nil {
		return false
	}
	step := uint64(nominalClockStep)
	if fast {
		step = fastClockStep
	}
	if ay.clock.step == step {
		return true
	}
	if ay.rendering {
		local := ay.localTick(tick)
		ay.tic(local)
		ay.clock.masterOrigin, ay.clock.localOrigin = tick, local
	}
	ay.clock.step = step
	if ay.rendering {
		for i := range ay.channels {
			ay.configureResampler(&ay.channels[i])
		}
	}
	return true
}

func (ay *AY) localTick(tick uint64) uint64 {
	if ay.clock == nil || !ay.rendering {
		return tick
	}
	return ay.clock.localOrigin + (tick-ay.clock.masterOrigin)*ay.clock.step
}

func (ay *AY) configureResampler(channel *ayChannel) {
	factor := ClockDenominator * samplePhaseScale
	if ay.clock != nil {
		factor /= ay.clock.step
	}
	channel.resampleRate = uint64(channel.rate) * factor
	// Keep the phase multiplication and subsequent addition in uint64 even
	// when a caller advances a long silent interval in a single operation.
	channel.maxResampleSpan = (sn.MaxUint64 - sampleUnit) / max(1, channel.resampleRate)
}
