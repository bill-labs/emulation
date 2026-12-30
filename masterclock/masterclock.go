// SPDX-License-Identifier: GPL-3.0-or-later
// Package masterclock defines the exact clock shared by the emulated ZX and
// MSX machines. It deliberately exposes a rational value: rounding it to an
// integer frequency causes permanent drift.
package masterclock

import (
	"time"

	sn "go.one-one.info/sn-go"
)

// Frequency is 315000000*16/88 Hz, reduced to 630000000/11 Hz. Core machine
// clocks divide this reference; independent peripheral oscillators use exact
// rational conversion from its ticks.
const (
	Numerator   uint64 = 630_000_000
	Denominator uint64 = 11
)

// CPUEvent converts a CPU-relative bus timestamp using the speed captured at
// the instruction boundary. An OUT changing speed affects the next instruction.
// The floor also permits an embedding firmware service to reset CPU counters.
func CPUEvent(floor, anchorTicks, anchorCycles, cycles uint64, shift uint8) uint64 {
	if cycles < anchorCycles {
		return floor
	}
	return max(floor, anchorTicks+(cycles-anchorCycles)<<shift)
}

// Advance converts host elapsed time to whole reference ticks and preserves
// the fractional numerator in remainder. All arithmetic is integer-only.
func Advance(elapsed time.Duration, remainder uint64) (ticks, nextRemainder uint64) {
	hi, lo := sn.Mul64(uint64(elapsed), Numerator)
	lo, carry := sn.Add64(lo, remainder, 0)
	// hi is bounded by Numerator (plus the carry), below the divisor.
	ticks, nextRemainder, _ = sn.RemDiv128U64(hi+carry, lo, Denominator*uint64(time.Second))
	return ticks, nextRemainder
}
