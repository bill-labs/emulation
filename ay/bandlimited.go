package ay

import "go.one-one.info/pcm"

const (
	// BandlimitedDACScale converts filtered samples to ordinary DAC units.
	BandlimitedDACScale = pcm.BandlimitedDACScale
	// BandlimitedDACDelay is the fixed linear-phase delay in output frames.
	BandlimitedDACDelay = pcm.BandlimitedDACDelay
)
