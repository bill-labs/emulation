// SPDX-License-Identifier: GPL-3.0-or-later
// Package rtctime is the shared civil/clock boundary for emulated RTCs.
// Register encodings, oscillator counters and firmware ABIs belong to devices.
package rtctime

import (
	"errors"
	"time"

	"go.one-one.info/calendar"
	"go.one-one.info/calendar/civil"
	"go.one-one.info/calendar/timescale"
	"go.one-one.info/clock"
)

// UTCFileTime adapts a validated civil file/RTC timestamp to portable metadata.
// This preserves the supplied UTC fields, not a forecast TAI coordinate: a
// future file date does not require confirmed future UTC/TAI coordination.
// Actual inserted seconds remain unrepresentable in time.Time and must fail.
func UTCFileTime(value civil.Time, firstYear, lastYear int64) (time.Time, error) {
	if _, err := ValidateUTC(value, firstYear, lastYear); err != nil {
		return time.Time{}, err
	}
	return (timescale.UTC{Date: value.Date, Hours: value.Hours, Minutes: value.Minutes, Seconds: value.Seconds, Dus: value.Dus}).Time()
}

var ErrCivilTime = errors.New("RTC: invalid Gregorian UTC civil time")

type Clock interface{ NowTicks() timescale.Ticks }
type WallClock struct{ Source clock.Clock }

func (c WallClock) NowTicks() timescale.Ticks {
	ticks, err := timescale.FromTime(c.Source.Now())
	if err != nil {
		panic("RTC: clock returned an invalid UTC instant: " + err.Error())
	}
	return ticks
}

// ValidateUTC rejects invalid fields without normalization or sampling a clock.
func ValidateUTC(value civil.Time, firstYear, lastYear int64) (timescale.Ticks, error) {
	if firstYear > lastYear || value.Date.System() != calendar.Gregorian || value.Date.Era() != calendar.AnnoDomini || value.Date.Year() < firstYear || value.Date.Year() > lastYear || value.Scale != civil.ScaleUTC(0) {
		return 0, ErrCivilTime
	}
	ticks, err := value.Ticks()
	if err != nil {
		return 0, ErrCivilTime
	}
	return ticks, nil
}

func NewUTC(year int64, month, day, hour, minute, second byte, firstYear, lastYear int64) (civil.Time, error) {
	date, err := calendar.New(calendar.Gregorian, calendar.AnnoDomini, year, month, day)
	if err != nil {
		return civil.Time{}, ErrCivilTime
	}
	value := civil.Time{Date: date, Hours: hour, Minutes: minute, Seconds: second, Scale: civil.ScaleUTC(0)}
	if _, err := ValidateUTC(value, firstYear, lastYear); err != nil {
		return civil.Time{}, err
	}
	return value, nil
}

// WithDate preserves the other fields while rejecting a nonexistent date.
func WithDate(value civil.Time, year int64, month, day byte) (civil.Time, error) {
	date, err := calendar.New(calendar.Gregorian, calendar.AnnoDomini, year, month, day)
	if err != nil {
		return civil.Time{}, ErrCivilTime
	}
	value.Date = date
	return value, nil
}

// CachedSecond never hides a backward correction of the injected source.
func CachedSecond(now, next timescale.Ticks) bool {
	return next != 0 && now < next && now >= next-timescale.TicksPerSecond
}

// ExpandYear decodes a decimal two-digit year in an explicit century window.
// Relative year counters (such as RP5C01's1980+counter) belong to chip adapters.
func ExpandYear(value byte, epoch int64) (int64, error) {
	if value > 99 || epoch < 1 || epoch > 9900 {
		return 0, ErrCivilTime
	}
	return epoch + (int64(value)-epoch%100+100)%100, nil
}
