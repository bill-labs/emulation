// SPDX-License-Identifier: GPL-3.0-or-later
// Package ym2413 models the Yamaha OPLL at its native sample cadence.
// See README.md for the hardware sources and the synthesis approximations.
package ym2413

// MasterTicksPerSample divides the common MSX reference first by 16 to obtain
// the OPLL input clock, then by 72 for one complete operator scan.
const MasterTicksPerSample uint64 = 16 * 72

const (
	customEnd = 8
	rhythmReg = 0x0e
	rhythmOn  = 0x20
)

// Chip owns the register latch, operator phases, envelopes and rhythm noise.
// Step advances one native sample regardless of whether a sink is attached.
type Chip struct {
	registers   [0x39]byte
	address     byte
	channels    [9]channel
	tick        uint64
	noise       uint32
	rhythmDelay int32
}

type channel struct {
	mod, car   operator
	modHistory [2]int32
	fnum       int
	block      uint
	patch      instrument
	volume     byte
	sustain    bool
}

type instrument [8]byte

// YM2413 instrument ROM data as exposed in hardware measurements and die
// verification. The three rows after the melodic presets are the rhythm pairs.
var presets = [...]instrument{
	{},
	{0x71, 0x61, 0x1e, 0x17, 0xd0, 0x78, 0x00, 0x17},
	{0x13, 0x41, 0x1a, 0x0d, 0xd8, 0xf7, 0x23, 0x13},
	{0x13, 0x01, 0x99, 0x00, 0xf2, 0xc4, 0x11, 0x23},
	{0x31, 0x61, 0x0e, 0x07, 0xa8, 0x64, 0x70, 0x27},
	{0x32, 0x21, 0x1e, 0x06, 0xe0, 0x76, 0x00, 0x28},
	{0x31, 0x22, 0x16, 0x05, 0xe0, 0x71, 0x00, 0x18},
	{0x21, 0x61, 0x1d, 0x07, 0x82, 0x81, 0x10, 0x07},
	{0x23, 0x21, 0x2d, 0x14, 0xa2, 0x72, 0x00, 0x07},
	{0x61, 0x61, 0x1b, 0x06, 0x64, 0x65, 0x10, 0x17},
	{0x41, 0x61, 0x0b, 0x18, 0x85, 0xf7, 0x71, 0x07},
	{0x13, 0x01, 0x83, 0x11, 0xfa, 0xe4, 0x10, 0x04},
	{0x17, 0xc1, 0x24, 0x07, 0xf8, 0xf8, 0x22, 0x12},
	{0x61, 0x50, 0x0c, 0x05, 0xc2, 0xf5, 0x20, 0x42},
	{0x01, 0x01, 0x55, 0x03, 0xc9, 0x95, 0x03, 0x02},
	{0x61, 0x41, 0x89, 0x03, 0xf1, 0xe4, 0x40, 0x13},
	{0x01, 0x01, 0x18, 0x0f, 0xdf, 0xf8, 0x6a, 0x6d},
	{0x01, 0x01, 0x00, 0x00, 0xc8, 0xd8, 0xa7, 0x48},
	{0x05, 0x01, 0x00, 0x00, 0xf8, 0xaa, 0x59, 0x55},
}

func (c *Chip) Select(address byte) { c.address = address & 0x3f }

// Write changes the selected register, at the boundary supplied by the caller.
func (c *Chip) Write(value byte) {
	address := c.address
	// The channel decoder repeats voices 1–3 at the end of each group.
	if address >= 0x10 && address%16 >= 9 {
		address -= 9
	}
	switch {
	case address < customEnd, address == rhythmReg:
		c.registers[address] = value
		for i := range c.channels {
			c.configure(i)
		}
	case address >= 0x10 && address <= 0x38:
		c.registers[address] = value
		c.configure(int(address & 15))
	}
}

func (c *Chip) configure(index int) {
	ch := &c.channels[index]
	high, level := c.registers[0x20+index], c.registers[0x30+index]
	ch.fnum = int(c.registers[0x10+index]) | int(high&1)<<8
	ch.block = uint(high>>1) & 7
	ch.sustain = high&0x20 != 0
	ch.volume = level
	modKey, carKey := high&0x10 != 0, high&0x10 != 0
	patch := level >> 4
	rhythm := c.registers[rhythmReg]
	if index >= 6 && rhythm&rhythmOn != 0 {
		patch = byte(index + 10)
		modMasks := [3]byte{0x10, 1, 4}
		carMasks := [3]byte{0x10, 8, 2}
		modKey = modKey || rhythm&modMasks[index-6] != 0
		carKey = carKey || rhythm&carMasks[index-6] != 0
	}
	ch.patch = presets[patch]
	if patch == 0 {
		ch.patch = instrument(c.registers[:customEnd])
	}
	// HH and TOM occupy modulator slots but are independent voices.
	ch.mod.key(modKey, index >= 7 && rhythm&rhythmOn != 0)
	ch.car.key(carKey, true)
}

// Step returns the nominal mono sum of the two analog DAC pins.
func (c *Chip) Step() int16 {
	mo, ro := c.StepOutputs()
	return mo + ro
}

// StepOutputs advances one operator scan and returns the integrated
// melody and percussion pins in nominal 11-bit per-voice mixer units.
// Each rhythm output appears again in the following scan, according to
// the documented time-slot schedule.
func (c *Chip) StepOutputs() (mo, ro int16) {
	c.tick++
	am := amplitudeModulation(c.tick)
	pmPhase := int(c.tick >> 10 & 7)
	rhythm := c.registers[rhythmReg]&rhythmOn != 0
	var melody, percussion int32
	for i := range c.channels {
		if rhythm && i >= 7 {
			continue
		}
		ch := &c.channels[i]
		sample := ch.melody(am, pitchModulation(ch.fnum, pmPhase), c.tick)
		if rhythm && i == 6 {
			percussion += sample
		} else {
			melody += sample
		}
	}
	// The HH and SD noise taps are three slots apart. Advance the
	// polynomial through all eighteen slots every native sample.
	if c.noise == 0 {
		c.noise = 1
	}
	if rhythm {
		percussion += c.rhythm(am, pmPhase)
		ro = int16(percussion + c.rhythmDelay)
		c.rhythmDelay = percussion
	} else {
		c.rhythmDelay = 0
	}
	c.noise = advanceNoise(c.noise)
	return int16(melody), ro
}

// Measured AM has a 960-sample minimum, a 192-sample maximum and
// 512-sample steps on either side of the triangle.
func amplitudeModulation(tick uint64) int {
	position := int(tick / 64 % 210)
	if position < 106 {
		return (position + 1) / 8
	}
	return (209 - position) / 8
}

// Vibrato is measured in half-FNUM units. Quantize the depth before
// applying the polarity and the four intermediate half-depth positions.
func pitchModulation(fnum, position int) int {
	depth := fnum >> 6
	switch position {
	case 0, 4:
		return 0
	case 1, 3:
		return depth / 2
	case 2:
		return depth
	case 5, 7:
		return -(depth / 2)
	default:
		return -depth
	}
}

func (o *operator) advance(ch *channel, index, pm int, tick uint64, resetPhase bool) uint32 {
	if o.advanceEnvelope(ch, index, tick) && resetPhase {
		o.phase = 0
	}
	return o.advancePhase(ch, index, pm)
}

func (ch *channel) melody(am, pm int, tick uint64) int32 {
	if ch.mod.stage == silent && ch.car.stage == silent {
		if ch.fnum != 0 {
			ch.mod.advancePhase(ch, 0, pm)
			ch.car.advancePhase(ch, 1, pm)
		}
		ch.modHistory = [2]int32{}
		return 0
	}
	p := ch.patch
	modPhase := ch.mod.advance(ch, 0, pm, tick, true)
	carPhase := ch.car.advance(ch, 1, pm, tick, true)
	fb := p[3] & 7
	if fb != 0 {
		feedback := (ch.modHistory[0] + ch.modHistory[1]) >> (8 - fb)
		modPhase += uint32(feedback) << sineIndexShift
	}
	mod := ch.mod.output(modPhase, p[3]&8 != 0, ch.level(0, int(p[2]&63)*2, am))
	// The carrier sees the previous modulator sample in two phase units.
	carPhase += uint32(ch.modHistory[0]) << (sineIndexShift + 1)
	car := ch.car.output(carPhase, p[3]&16 != 0, ch.level(1, int(ch.volume&15)*8, am))
	ch.modHistory[1], ch.modHistory[0] = ch.modHistory[0], mod
	return dacOutput(car)
}

// A full scan of the measured 23-bit noise recurrence can be unrolled
// in two groups of nine updates. The second group consumes the feedback
// bits produced by the first group.
func advanceNoise(state uint32) uint32 {
	const mask9 = (1 << 9) - 1
	first := (state ^ state>>14) & mask9
	second := ((state >> 9) ^ first) & mask9
	return state>>18 | (first|second<<9)<<5
}

func (c *Chip) rhythm(am, pmPhase int) int32 {
	hh, cymbal := &c.channels[7], &c.channels[8]
	hhPM := pitchModulation(hh.fnum, pmPhase)
	cymbalPM := pitchModulation(cymbal.fnum, pmPhase)
	// The metallic oscillators free-run. The tom uses its normal sine
	// phase generator and restarts at the attack boundary.
	hatPhase := hh.mod.advance(hh, 0, hhPM, c.tick, false)
	snarePhase := hh.car.advance(hh, 1, hhPM, c.tick, false)
	tomPhase := cymbal.mod.advance(cymbal, 0, cymbalPM, c.tick, true)
	cymbalPhase := cymbal.car.advance(cymbal, 1, cymbalPM, c.tick, false)

	// Hardware measurements identify a five-bit coupled phase function.
	// Solution 8 from the published experiment fixes the otherwise
	// undetermined relative initial phase of the two oscillators.
	hat, cym := hatPhase>>sineIndexShift, cymbalPhase>>sineIndexShift
	metal := (cym>>5 ^ cym>>3) & (hat>>7 ^ hat>>2) & (cym>>5 ^ hat>>3) & 1
	// The HH phase depends on both this shared bit and its noise tap.
	hatPhase = [...]uint32{0x2d0, 0x34, 0x234, 0xd0}[2*(c.noise&1)+metal] << sineIndexShift
	// The SD uses the carrier phase bit and the noise tap three slots later.
	snareSign := snarePhase >> (sineIndexShift + 8) & 1
	snareNoise := c.noise >> 3 & 1
	snarePhase = (snareSign<<9 | (snareSign^snareNoise)<<8) << sineIndexShift
	cymbalPhase = (0x300 - metal*0x200) << sineIndexShift

	return dacOutput(hh.mod.output(hatPhase, false, hh.level(0, int(hh.volume>>4)*8, am))) +
		dacOutput(hh.car.output(snarePhase, false, hh.level(1, int(hh.volume&15)*8, am))) +
		dacOutput(cymbal.mod.output(tomPhase, false, cymbal.level(0, int(cymbal.volume>>4)*8, am))) +
		dacOutput(cymbal.car.output(cymbalPhase, false, cymbal.level(1, int(cymbal.volume&15)*8, am)))
}
