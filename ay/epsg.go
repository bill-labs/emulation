package ay

// Register maps for the AY8930, DS50010C pp. 6–7. RD is the same
// physical register in both banks and is handled separately.
var epsgRegisterMask = [16]byte{
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0x3f, 0x3f, 0x3f, 0xff, 0xff, 0xff, 0xff, 0xff,
}

var epsgBankBMask = [16]byte{
	0xff, 0xff, 0xff, 0xff, 0x0f, 0x0f, 0x0f, 0x0f,
	0x0f, 0xff, 0xff, 0, 0, 0, 0, 0,
}

// The AY8930 datasheet (p. 15) specifies the same nominal logarithmic
// voltage ratio as the YM2149, with DAC codes 0 and 1 at the zero level.
var epsgVolumeTable = [32]int32{
	0, 0, 215, 255, 304, 362, 430, 511,
	608, 724, 861, 1023, 1217, 1448, 1722, 2047,
	2435, 2896, 3444, 4095, 4870, 5792, 6888, 8191,
	9741, 11584, 13776, 16383, 19483, 23169, 27553, 32767,
}

// In compatibility mode the DAC's low bit is forced to one.
var epsgCompatVolumeTable = [32]int32{
	0, 0, 255, 255, 362, 362, 511, 511,
	724, 724, 1023, 1023, 1448, 1448, 2047, 2047,
	2896, 2896, 4095, 4095, 5792, 5792, 8191, 8191,
	11584, 11584, 16383, 16383, 23169, 23169, 32767, 32767,
}

func (ay *AY) expanded() bool {
	return ay.model == AY8930 && ay.registers[13]&0xe0 == 0xa0
}

func (ay *AY) bankBSelected() bool {
	return ay.expanded() && ay.registers[13]&0x10 != 0
}

func (ay *AY) registerMask(register int) byte {
	if ay.model == AY8930 && (register == 13 || ay.expanded()) {
		return epsgRegisterMask[register]
	}
	return ayRegisterMask[register]
}

func (ay *AY) selectVolumes() {
	switch ay.model {
	case AY38910:
		ay.volumes = &ay38910VolumeTable
	case AY8930:
		ay.volumes = &epsgCompatVolumeTable
		if ay.expanded() {
			ay.volumes = &epsgVolumeTable
		}
	default:
		ay.volumes = &ayVolumeTable
	}
}

func (ay *AY) writeEPSGMode(value byte, tick uint64) {
	ay.tic(tick)
	wasExpanded := ay.expanded()
	ay.registers[13] = value
	if wasExpanded != ay.expanded() {
		// Changing the operating mode initializes the full register
		// array, except for the mode-select code in RD. Moving between
		// banks A and B in the expanded mode preserves both banks.
		ay.registers = [16]byte{13: value & 0xf0}
		ay.bankB = [16]byte{}
		ay.resetGenerators(tick)
		return
	}
	if ay.rendering {
		ay.restartEnvelope(0, tick)
	}
}

func (ay *AY) writeEPSGBankB(register int, value byte, tick uint64) {
	mask := epsgBankBMask[register]
	if mask == 0 {
		return
	}
	value &= mask
	old := ay.bankB[register]
	ay.bankB[register] = value
	if !ay.rendering {
		return
	}
	switch register {
	case 0, 1, 2, 3:
		if value != old {
			ay.tic(tick)
			ay.setEnvelopePeriod(1+register/2, tick)
		}
	case 4, 5:
		ay.tic(tick)
		ay.restartEnvelope(register-3, tick)
	case 6, 7, 8:
		if value != old {
			ay.updateChannel(tick, register-6, ayUpdateTone)
		}
	case 9, 10:
		if value != old {
			ay.tic(tick)
			ay.expNoise.setMasks(tick, ay.bankB[9], ay.bankB[10])
		}
	}
}

var epsgDuty = [9]uint8{1, 2, 4, 8, 16, 24, 28, 30, 31}

func (ay *AY) pulseDuty(id int) uint8 {
	if !ay.expanded() {
		return 16
	}
	return epsgDuty[min(ay.bankB[6+id], 8)]
}
