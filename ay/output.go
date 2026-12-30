package ay

import (
	"go.one-one.info/pcm"
	sn "go.one-one.info/sn-go"
)

// OutputCoupling models a first-order AC-coupled analog output. Input and
// output use signed-16 sample units; the sum of several DACs may exceed them.
type OutputCoupling struct {
	coefficient float64
	baseline    float64
}

func NewOutputCoupling(rate uint32, cutoffHz float64) OutputCoupling {
	return OutputCoupling{coefficient: -sn.FloatExpm1(-2 * sn.Pi * cutoffHz / float64(rate))}
}

func (c *OutputCoupling) Process(sample float64) float64 {
	difference := sample - c.baseline
	c.baseline += c.coefficient * difference
	output := sample - c.baseline
	// Settle well below one PCM16 quantization step so an idle line becomes
	// exactly silent and does not keep downstream audio processing active.
	if output > -1.0/256 && output < 1.0/256 {
		c.baseline = sample
		return 0
	}
	return output
}

type coupledSource struct {
	*pcm.Generator
	coupling OutputCoupling
}

func (s *coupledSource) Receive(dst []int16, count int) int {
	got := s.Generator.Receive(dst, count)
	for i, sample := range dst[:got] {
		dst[i] = int16(sn.FloatRound(s.coupling.Process(float64(sample))))
	}
	return got
}
