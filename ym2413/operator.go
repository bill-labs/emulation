// SPDX-License-Identifier: GPL-3.0-or-later
package ym2413

import sn "go.one-one.info/sn-go"

type envelopeStage uint8

const (
	silent envelopeStage = iota
	damp
	attack
	decay
	sustain
	release
)

const (
	envelopeMax        = 127
	envelopeMute       = 124
	sineIndexShift     = 32 - 10
	phaseFractionShift = 32 - 19
)

type operator struct {
	phase uint32
	level int
	on    bool
	stage envelopeStage
}

// A melodic modulator retains its envelope after key-off. Independent
// percussion operators and melodic carriers enter the release phase.
func (o *operator) key(on, releaseOnOff bool) {
	if o.on == on {
		return
	}
	o.on = on
	if on {
		if o.stage == silent {
			o.level = envelopeMax
		}
		o.stage = damp
	} else if releaseOnOff && o.stage != silent {
		o.stage = release
	}
}

var multipleTwice = [...]int{1, 2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 20, 24, 24, 30, 30}

// The pitch counter retains ten phase bits and nine fractional bits.
// Apply PM in half-FNUM units before truncating to the counter grid.
func (o *operator) advancePhase(ch *channel, index, pm int) uint32 {
	mode := ch.patch[index]
	number := 2 * ch.fnum
	if mode&0x40 != 0 {
		number += pm
	}
	increment := (number * multipleTwice[mode&15]) << ch.block >> 2
	o.phase += uint32(increment) << phaseFractionShift
	return o.phase
}

func (ch *channel) effectiveRate(index int, rate byte) int {
	if rate == 0 {
		return 0
	}
	ks := int(ch.block)*2 + (ch.fnum >> 8)
	if ch.patch[index]&0x10 == 0 {
		ks >>= 2
	}
	return min(63, int(rate)*4+ks)
}

// These masks encode the measured intervals between EG transitions.
// The subdivisions of the highest rates use a separate
// four-sample cadence, also observed on hardware in 2017.
var envelopePattern = [...]uint8{0xaa, 0xba, 0xee, 0xfe}

func fastEnvelopeBit(rate int, tick uint64) int {
	return int(envelopePattern[rate&3] >> ((tick >> 1) & 6) & 1)
}

func decayIncrement(rate int, tick uint64) int {
	switch {
	case rate < 4:
		return 0
	case rate < 52:
		shift := uint(13 - rate/4)
		if tick&((uint64(1)<<shift)-1) != 0 {
			return 0
		}
		return int(envelopePattern[rate&3] >> (tick >> shift & 7) & 1)
	case rate < 56:
		return int(tick&1) | fastEnvelopeBit(rate, tick)
	case rate < 60:
		return 1 + fastEnvelopeBit(rate, tick)
	default:
		return 2
	}
}

// An attack burst contains four adjacent steps at rates below 48.
// Measurements show an integer exponential decrement at every step,
// with a shorter shift for rates 48..59.
func attackShift(rate int, tick uint64) uint {
	switch {
	case rate < 4 || rate >= 60:
		return 0
	case rate < 48:
		shift := uint(13 - rate/4)
		if tick&((uint64(1)<<shift)-1)&^uint64(3) != 0 ||
			envelopePattern[rate&3]>>(tick>>shift&7)&1 == 0 {
			return 0
		}
		return 4
	default:
		return uint(16 - rate/4 - fastEnvelopeBit(rate, tick))
	}
}

func (o *operator) darken(rate int, tick uint64) {
	o.level = min(envelopeMax, o.level+decayIncrement(rate, tick))
}

// advanceEnvelope reports a phase reset at the end of damp. The
// attenuation counter continues to 127 even though levels 124..127
// already produce the silent DAC code.
func (o *operator) advanceEnvelope(ch *channel, index int, tick uint64) (restart bool) {
	p := ch.patch
	switch o.stage {
	case damp:
		if o.level < envelopeMute {
			o.darken(ch.effectiveRate(index, 12), tick)
			if o.level < envelopeMute {
				break
			}
			o.level = envelopeMute
		}
		o.stage = attack
		if ch.effectiveRate(index, p[4+index]>>4) >= 60 {
			o.level, o.stage = 0, decay
		}
		restart = true
	case attack:
		if shift := attackShift(ch.effectiveRate(index, p[4+index]>>4), tick); shift != 0 {
			o.level = max(0, o.level-(o.level>>shift)-1)
			if o.level == 0 {
				o.stage = decay
			}
		}
	case decay:
		// SL compares the high four bits, even when a fast step skips
		// the nominal target or the register is changed during decay.
		if o.level>>3 == int(p[6+index]>>4) {
			o.stage = sustain
		} else {
			o.darken(ch.effectiveRate(index, p[4+index]&15), tick)
			if o.level>>3 == int(p[6+index]>>4) {
				o.stage = sustain
			}
		}
	case sustain:
		if p[index]&0x20 == 0 {
			o.darken(ch.effectiveRate(index, p[6+index]&15), tick)
		}
	case release:
		rate := p[6+index] & 15
		switch {
		case ch.sustain:
			rate = 5
		case p[index]&0x20 == 0:
			rate = 7
		}
		o.darken(ch.effectiveRate(index, rate), tick)
		if o.level == envelopeMax {
			o.stage = silent
		}
	}
	return restart
}

func (ch *channel) level(index, total, am int) int {
	p := ch.patch
	// Table III-5's 3 dB/oct column in 0.375 dB units, at block 7.
	keyLevels := [...]int{0, 24, 32, 37, 40, 43, 45, 47, 48, 50, 51, 52, 53, 54, 55, 56}
	ks := p[2+index] >> 6
	if ks != 0 {
		level := max(0, keyLevels[ch.fnum>>5]-8*(7-int(ch.block)))
		scale := [...]int{0, 1, 2, 4}
		total += level * scale[ks] / 2
	}
	if p[index]&0x80 != 0 {
		total += am
	}
	return total
}

// The die ROM has a logarithmic quarter sine and an exponential table.
// For OPLL the eleven useful operator bits feed phase modulation, while
// the output DAC receives nine bits in one's-complement representation.
const logSign = 1 << 15

var logWave = func() (out [1024]uint16) {
	var quarter [256]uint16
	for i := range quarter {
		angle := sn.Pi * (float64(i) + 0.5) / 512
		quarter[i] = uint16(sn.FloatRound(-256 * sn.FloatLog2(sn.FloatSin(angle))))
	}
	for i := range out {
		index := i & 255
		if i&256 != 0 {
			index ^= 255
		}
		out[i] = quarter[index]
		if i&512 != 0 {
			out[i] |= logSign
		}
	}
	return
}()

var expTable = func() (out [256]int32) {
	for i := range out {
		out[i] = 1024 + int32(sn.FloatRound(1024*(sn.FloatExp2(float64(i)/256)-1)))
	}
	return
}()

// output returns the modulator-scale signed code. The exponent is
// expanded before truncation, so FM retains two phase steps per unit.
func (o *operator) output(phase uint32, halfWave bool, total int) int32 {
	if o.stage == silent || o.level >= envelopeMute || halfWave && phase>>31 != 0 {
		return 0
	}
	wave := logWave[phase>>sineIndexShift]
	log := int(wave&^logSign) + min(envelopeMax, o.level+total)*16
	value := expTable[255-(log&255)] * 2 >> uint(log>>8)
	if wave&logSign != 0 {
		value = ^value
	}
	return value >> 1
}

// Scale the physical signed DAC code to the mixer's nominal 11-bit
// per-voice units. Positive zero is the silent reference.
func dacOutput(sample int32) int32 { return sample >> 3 << 3 }
