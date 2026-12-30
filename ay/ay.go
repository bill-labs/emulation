package ay

import (
	"go.one-one.info/emulation/masterclock"
	"go.one-one.info/pcm"
)

// ClockNumerator/ClockDenominator describe the chip renderer's canonical tick
// rate. Machines convert their own master clock to this rational boundary once;
// all register writes and Tic calls then use canonical ticks.
const (
	ClockNumerator   uint64 = masterclock.Numerator
	ClockDenominator uint64 = masterclock.Denominator
)

// Tone and noise period counters share the clock divided by eight.
// One PSG clock corresponds to 32 canonical master ticks.
const psgCounterTicks = 256

var ayRegisterMask = [16]byte{
	0xff, 0x0f, 0xff, 0x0f, 0xff, 0x0f,
	0x1f, 0xff, 0x1f, 0x1f, 0x1f, 0xff, 0xff, 0x0f, 0xff, 0xff,
}

var ayVolumeTable = [32]int32{
	0, 181, 215, 255, 304, 362, 430, 511,
	608, 724, 861, 1023, 1217, 1448, 1722, 2047,
	2435, 2896, 3444, 4095, 4870, 5792, 6888, 8191,
	9741, 11584, 13776, 16383, 19483, 23169, 27553, 32767,
}

// AY-3-8910 has 16 DAC levels. These relative voltages come from the
// published CPC hardware measurements by Grim and Zik, scaled to 32767.
// Each level lasts two PSG/8 envelope counter periods.
var ay38910VolumeTable = [32]int32{
	0, 0, 115, 115, 347, 347, 579, 579,
	1042, 1042, 1389, 1389, 2084, 2084, 3358, 3358,
	4052, 4052, 6600, 6600, 9147, 9147, 12157, 12157,
	16094, 16094, 20378, 20378, 26399, 26399, 32767, 32767,
}

// Model selects the DAC, envelope and noise reset behavior of the PSG.
type Model uint8

const (
	YM2149 Model = iota
	AY38910
	AY8930
)

// The tone and noise disable bits bypass their respective generators. The
// mixer gates the DAC level, including when both generators are bypassed.
var ayMixTable = [16]bool{
	true, true, true, true, false, true, false, true,
	false, false, true, true, false, false, false, true,
}

const (
	ayToneState uint32 = 1 << iota
	ayNoiseState
	ayUseTone
	ayUseNoise
	ayUseEnvelope
	ayChannelEnabled
)

const (
	ayUpdateTone uint32 = 1 << iota
	ayUpdateMixer
	ayUpdateVolume
	ayUpdateAll = ayUpdateTone | ayUpdateMixer | ayUpdateVolume
)

type ayChannel struct {
	timestamp       uint64
	sampleTS        uint64
	resampleCounter uint64
	resampleAcc     int64
	toneStart       uint64
	toneNext        uint64
	toneLen         uint64
	flags           uint32
	rate            uint32
	resampleRate    uint64
	maxResampleSpan uint64
	fixedVolume     byte
	pulseDuty       uint8 // high portion of a full period, in thirty-seconds
	envelopeIndex   uint8
	generator       *pcm.Generator
	bandlimited     *pcm.BandlimitedDAC
	pulsePeriod     uint64 // pending full period for the AY8930, zero for other models
}

type rendererOutput uint8

const (
	dacOutput rendererOutput = iota
	coupledOutput
	bandlimitedOutput
)

func (channel *ayChannel) usesNoise() bool {
	const enabledNoise = ayChannelEnabled | ayUseNoise
	return channel.flags&enabledNoise == enabledNoise
}

// AY is the bus-visible programmable sound generator. Its registers and I/O pins
// always exist; the renderer can be attached or detached independently.
type AY struct {
	registers    [16]byte
	bankB        [16]byte
	index        byte
	pins         [2]byte
	channels     [3]ayChannel
	sources      [3]pcm.Source
	envelopes    [3]envelope
	noise        noiseGenerator
	expNoise     epsgNoise
	model        Model
	volumes      *[32]int32
	rendering    bool
	dividerTicks uint64
	clock        *clockDomain
}

// NewAY constructs a YM2149, the default PSG model.
func NewAY() *AY {
	return NewAYWithModel(YM2149)
}

// NewAYWithModel constructs the selected PSG variant.
func NewAYWithModel(model Model) *AY {
	ay := &AY{model: model, dividerTicks: psgCounterTicks}
	ay.pins[0], ay.pins[1] = 0xff, 0xff
	return ay
}

// Reset models the active-low RESET pin. The AY-3-8910 datasheet specifies
// that it clears every PSG register; externally driven I/O pins remain inputs
// to the chip. Rendered audio up to tick is retained, while all later output
// has a zero DAC level until the guest programs a channel again.
func (ay *AY) Reset(tick uint64) {
	tick = ay.localTick(tick)
	ay.tic(tick)
	ay.index = 0
	ay.registers = [16]byte{}
	ay.bankB = [16]byte{}
	ay.resetGenerators(tick)
}

// Reinitialize the internal generators after RESET or a change of AY8930
// operating mode, preserving all PCM already accumulated through tick.
func (ay *AY) resetGenerators(tick uint64) {
	if !ay.rendering {
		return
	}
	ay.selectVolumes()
	ay.restartEnvelopes(tick)
	ay.resetNoise(tick)
	for i := range ay.channels {
		channel := &ay.channels[i]
		timestamp := channel.timestamp
		sampleTS := channel.sampleTS
		resampleCounter := channel.resampleCounter
		resampleAcc := channel.resampleAcc
		rate := channel.rate
		resampleRate := channel.resampleRate
		maxResampleSpan := channel.maxResampleSpan
		generator := channel.generator
		bandlimited := channel.bandlimited
		*channel = ayChannel{
			timestamp:       timestamp,
			sampleTS:        sampleTS,
			resampleCounter: resampleCounter,
			resampleAcc:     resampleAcc,
			toneStart:       timestamp,
			flags:           ayToneState,
			rate:            rate,
			resampleRate:    resampleRate,
			maxResampleSpan: maxResampleSpan,
			generator:       generator,
			bandlimited:     bandlimited,
		}
		ay.configureChannel(i, ayUpdateAll)
	}
}

// AttachRenderer exposes AC-coupled mono PCM for each voice. A machine that
// models the PSG's analog summing circuit can instead attach the DAC outputs.
func (ay *AY) AttachRenderer(rate uint32, capacity int) {
	ay.attachRenderer(rate, capacity, coupledOutput)
}

// AttachDACRenderer exposes the three unipolar DAC levels before AC coupling
// and board-specific mixing, using the same sample grid as AttachRenderer.
func (ay *AY) AttachDACRenderer(rate uint32, capacity int) {
	ay.attachRenderer(rate, capacity, dacOutput)
}

// AttachBandlimitedDACRenderer reconstructs a band-limited version of the
// three DAC signals directly from transitions. Samples have a nominal amplitude
// of 1/BandlimitedDACScale of the raw DAC and BandlimitedDACDelay frames of
// filter delay.
func (ay *AY) AttachBandlimitedDACRenderer(rate uint32, capacity int) {
	ay.attachRenderer(rate, capacity, bandlimitedOutput)
}

func (ay *AY) attachRenderer(rate uint32, capacity int, output rendererOutput) {
	if ay.rendering {
		return
	}
	if ay.clock != nil {
		ay.clock.masterOrigin, ay.clock.localOrigin = 0, 0
	}
	for i := range ay.channels {
		channel := &ay.channels[i]
		*channel = ayChannel{
			rate:      rate,
			generator: pcm.NewGenerator(rate, capacity),
			flags:     ayToneState,
		}
		ay.configureResampler(channel)
		ay.sources[i] = channel.generator
		switch output {
		case bandlimitedOutput:
			channel.bandlimited = pcm.NewBandlimitedDAC(channel.generator, sampleUnit, BandlimitedDACScale)
		case coupledOutput:
			ay.sources[i] = &coupledSource{
				Generator: channel.generator,
				coupling:  NewOutputCoupling(rate, 7.2),
			}
		}
	}
	ay.rendering = true
	ay.resetGenerators(0)
}

func (ay *AY) DetachRenderer() {
	if !ay.rendering {
		return
	}
	for i := range ay.channels {
		ay.channels[i].generator = nil
		ay.channels[i].bandlimited = nil
	}
	ay.sources = [3]pcm.Source{}
	ay.rendering = false
}

func (ay *AY) Rendering() bool { return ay.rendering }

func (ay *AY) Sources() [3]pcm.Source {
	if !ay.rendering {
		return [3]pcm.Source{}
	}
	return ay.sources
}

func (ay *AY) WriteIndex(value byte) {
	if ay.model != AY8930 {
		value &= 0x0f
	}
	ay.index = value
}

// WriteRegister is a host-service write without changing the guest's address
// latch. Ordinary port accesses continue to use WriteIndex/WriteData.
func (ay *AY) WriteRegister(register, value byte, tick uint64) {
	index := ay.index
	ay.index = register & 15
	ay.WriteData(value, tick)
	ay.index = index
}

func (ay *AY) WriteData(value byte, tick uint64) {
	tick = ay.localTick(tick)
	register := int(ay.index)
	if register >= 16 {
		return // AY8930 chip address does not match
	}
	if ay.model == AY8930 {
		if register == 13 {
			ay.writeEPSGMode(value, tick)
			return
		}
		if ay.bankBSelected() {
			ay.writeEPSGBankB(register, value, tick)
			return
		}
	}
	value &= ay.registerMask(register)
	old := ay.registers[register]
	ay.registers[register] = value
	ay.trigger(tick, register, value, old)
}

func (ay *AY) ReadData() byte {
	register := int(ay.index)
	if register >= 16 {
		return 0xff
	}
	if register != 13 && ay.bankBSelected() {
		return ay.bankB[register]
	}
	if register >= 14 {
		value := ay.Pins(register - 14)
		if ay.model == AY8930 {
			value &= ay.pins[register-14]
		}
		return value
	}
	return ay.registers[register]
}

func (ay *AY) Pins(port int) byte {
	if port < 0 || port > 1 {
		return 0xff
	}
	direction := byte(0x40 << port)
	if ay.registers[7]&direction != 0 {
		return ay.registers[14+port]
	}
	return ay.pins[port]
}

func (ay *AY) SetPins(port int, value byte) {
	if port >= 0 && port < 2 {
		ay.pins[port] = value
	}
}

// SaveRegisters returns the original 16-register array (bank A on AY8930).
func (ay *AY) SaveRegisters() [16]byte { return ay.registers }

func (ay *AY) LoadRegisters(registers [16]byte, tick uint64) {
	tick = ay.localTick(tick)
	ay.tic(tick)
	wasExpanded := ay.expanded()
	if ay.model == AY8930 {
		ay.registers[13] = registers[13]
		if wasExpanded != ay.expanded() {
			ay.bankB = [16]byte{}
		}
	}
	for i := range registers {
		ay.registers[i] = registers[i] & ay.registerMask(i)
	}
	if ay.rendering {
		if wasExpanded != ay.expanded() {
			ay.resetGenerators(tick)
			return
		}
		for i := range ay.channels {
			ay.configureChannel(i, ayUpdateAll)
		}
		ay.restartEnvelopes(tick)
		ay.setNoisePeriod(tick, ay.registers[6])
	}
}

func (ay *AY) Tic(tick uint64) {
	ay.tic(ay.localTick(tick))
}

func (ay *AY) tic(tick uint64) {
	if !ay.rendering {
		return
	}
	var listening [3]*ayChannel
	count := 0
	for i := range ay.channels {
		channel := &ay.channels[i]
		if channel.usesNoise() {
			listening[count] = channel
			count++
		} else {
			ay.syncChannel(channel, tick, 0)
		}
	}
	if count == 0 {
		return
	}
	if ay.model == AY8930 {
		ay.renderEPSGNoise(tick, listening[:count])
		return
	}
	// Noise listeners share a render cursor. Writes that change a listener
	// render all of them up to the write first. With nobody listening the
	// generator can skip the silent interval as soon as a channel rejoins.
	for start := listening[0].timestamp; start < tick; {
		ay.noise.advance(start)
		until := min(tick, ay.noise.nextShift())
		noise := ((ay.noise.state ^ ay.noise.invert) & 1) * ayNoiseState
		for _, channel := range listening[:count] {
			ay.syncChannel(channel, until, noise)
		}
		start = until
	}
}

func (ay *AY) getSample(channel *ayChannel, tick uint64, volume byte, noise uint32) {
	if tick <= channel.timestamp {
		return
	}
	if channel.flags&ayChannelEnabled == 0 {
		span := min(tick-channel.timestamp, channel.maxResampleSpan)
		tick = channel.timestamp + span
		if channel.pulsePeriod == 0 {
			channel.advanceTone(tick)
		} else if tick >= channel.toneNext {
			channel.advancePulse(tick)
		}
		channel.timestamp = tick
		if channel.bandlimited != nil {
			channel.sampleTS, channel.resampleCounter = channel.bandlimited.Advance(0, channel.resampleRate*span)
			return
		}
		counter := channel.resampleCounter + channel.resampleRate*span
		if counter >= sampleUnit {
			produced := counter / sampleUnit
			// Finish the audible part of the current frame before skipping
			// the remaining silent frames in bulk.
			if channel.resampleAcc != 0 {
				channel.sampleTS++
				channel.generator.AddSample(channel.sampleTS, int16(channel.resampleAcc/int64(sampleUnit)))
				produced--
			}
			if produced != 0 {
				channel.sampleTS += produced
				channel.generator.AddSample(channel.sampleTS, 0)
			}
			counter %= sampleUnit
			channel.resampleAcc = 0
		}
		channel.resampleCounter = counter
		return
	}

	var sample int32
	if ayMixTable[(channel.flags|noise)&0x0f] {
		sample = ay.volumes[volume]
	}

	start := channel.timestamp
	span := min(tick-start, channel.maxResampleSpan)
	if channel.flags&ayUseTone != 0 {
		if until := channel.toneNext - start; until != 0 && until < span {
			span = until
		}
	}
	channel.timestamp += span
	if channel.pulsePeriod == 0 {
		channel.advanceTone(channel.timestamp)
	} else if channel.timestamp >= channel.toneNext {
		channel.advancePulse(channel.timestamp)
	}

	if channel.bandlimited != nil {
		channel.sampleTS, channel.resampleCounter = channel.bandlimited.Advance(int16(sample), channel.resampleRate*span)
		return
	}

	xlen := channel.resampleRate * span
	counter := channel.resampleCounter + xlen
	if counter >= sampleUnit {
		remain := sampleUnit - channel.resampleCounter
		channel.resampleAcc += int64(sample) * int64(remain)
		value := channel.resampleAcc / int64(sampleUnit)
		channel.sampleTS++
		channel.generator.AddSample(channel.sampleTS, int16(value))
		counter -= sampleUnit
		for counter >= sampleUnit {
			channel.sampleTS++
			channel.generator.AddSample(channel.sampleTS, int16(sample))
			counter -= sampleUnit
		}
		channel.resampleAcc = int64(sample) * int64(counter)
	} else {
		channel.resampleAcc += int64(sample) * int64(xlen)
	}
	channel.resampleCounter = counter
}

func (ay *AY) syncChannel(channel *ayChannel, tick uint64, noise uint32) {
	if channel.flags&(ayChannelEnabled|ayUseEnvelope) == ayChannelEnabled|ayUseEnvelope {
		// Each renderer reads the same envelope timeline. Channel volume and
		// mixer writes can neither start it nor change its phase.
		phase := ay.envelopes[channel.envelopeIndex]
		for channel.timestamp < tick {
			if ay.model == AY8930 {
				phase.advanceEPSG(channel.timestamp)
			} else {
				phase.advance(channel.timestamp)
			}
			until := tick
			if phase.next != 0 {
				next := phase.next
				// The GI envelope advances after every second terminal
				// count. Skip the intermediate count when the DAC level
				// is unchanged, retaining its phase in the state.
				if ay.model == AY38910 && phase.steps&1 == 0 {
					next += phase.period
				}
				until = min(until, next)
			}
			volume := phase.level()
			for channel.timestamp < until {
				ay.getSample(channel, until, volume, noise)
			}
		}
		return
	}
	for channel.timestamp < tick {
		ay.getSample(channel, tick, channel.fixedVolume, noise)
	}
}

func nonzeroPeriod(value uint32) uint64 {
	if value == 0 {
		return 1
	}
	return uint64(value)
}

func (ay *AY) updateChannel(tick uint64, id int, mask uint32) {
	channel := &ay.channels[id]
	joinsNoise := mask&ayUpdateVolume != 0 && ay.registers[8+id] != 0 && ay.registers[7]&(8<<id) == 0
	if channel.usesNoise() || joinsNoise {
		ay.tic(tick)
	} else {
		ay.syncChannel(channel, tick, 0)
	}
	ay.configureChannel(id, mask)
}

func (ay *AY) configureChannel(id int, mask uint32) {
	channel := &ay.channels[id]
	if mask&ayUpdateVolume != 0 {
		value := ay.registers[8+id]
		expanded := ay.expanded()
		volumeMask := byte(0x0f)
		envelopeBit := byte(0x10)
		channel.envelopeIndex = 0
		if expanded {
			volumeMask, envelopeBit = 0x1f, 0x20
			channel.envelopeIndex = uint8(id)
		}
		if value == 0 || expanded && value == 1 {
			channel.flags &^= ayChannelEnabled
		} else {
			channel.flags |= ayChannelEnabled
		}
		channel.fixedVolume = value & volumeMask
		if value&envelopeBit != 0 {
			channel.flags |= ayUseEnvelope
		} else {
			channel.flags &^= ayUseEnvelope
		}
		if !expanded && channel.fixedVolume != 0 {
			channel.fixedVolume = channel.fixedVolume<<1 | 1
		}
	}
	if mask&ayUpdateMixer != 0 {
		value := ay.registers[7]
		if value&(1<<id) == 0 {
			channel.flags |= ayUseTone
		} else {
			channel.flags &^= ayUseTone
		}
		if value&(1<<(id+3)) == 0 {
			channel.flags |= ayUseNoise
		} else {
			channel.flags &^= ayUseNoise
		}
	}
	if mask&ayUpdateTone != 0 {
		register := id << 1
		period := nonzeroPeriod(uint32(ay.registers[register]) | uint32(ay.registers[register+1])<<8)
		if ay.model == AY8930 {
			channel.setPulsePeriod(period, ay.pulseDuty(id), ay.dividerTicks)
		} else {
			channel.setTonePeriod(period, ay.dividerTicks)
		}
	}
}

func (ay *AY) trigger(tick uint64, register int, value, old byte) {
	if !ay.rendering {
		return
	}
	switch register {
	case 0, 2, 4:
		if value != old {
			ay.updateChannel(tick, register>>1, ayUpdateTone)
		}
	case 1, 3, 5:
		if value != old {
			ay.updateChannel(tick, register>>1, ayUpdateTone)
		}
	case 6:
		if value != old {
			ay.tic(tick)
			ay.setNoisePeriod(tick, value)
		}
	case 7:
		if value&0x3f != old&0x3f {
			ay.tic(tick)
			for i := range ay.channels {
				ay.configureChannel(i, ayUpdateMixer)
			}
		}
	case 8, 9, 10:
		if value != old {
			ay.updateChannel(tick, register-8, ayUpdateVolume)
		}
	case 11, 12:
		if value != old {
			ay.tic(tick)
			ay.setEnvelopePeriod(0, tick)
		}
	case 13:
		// Writing the shape register restarts the envelope even when the four
		// effective bits did not change. The old C implementation incorrectly
		// optimized this observable write away.
		ay.tic(tick)
		ay.restartEnvelope(0, tick)
	}
}
