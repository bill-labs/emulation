// SPDX-License-Identifier: GPL-3.0-or-later
// Package i8253 models Intel's three independent counters in input-clock ticks.
// It has no PC clock, IRQ controller or host clock. New8254 adds read-back.
package i8253

import sn "go.one-one.info/sn-go"

type PIT struct {
	Channels [3]Counter
	readBack bool
}

type Counter struct {
	pendingReload                  uint32
	oneShotReload                  uint32 // modes 1/5 count register, distinct from the active count
	loadAt                         uint64
	mode, access                   byte
	lowFirst                       bool // mode3 reload may start with a low half-cycle
	bcd, gate, programmed, running bool
	low                            byte
	writeHigh, readHigh            bool
	reload                         uint32
	start, paused                  uint64
	latched                        bool
	latch                          uint16
	latchHigh                      bool
	last, derived                  uint64
	Falling                        uint64
	control, statusLatch           byte
	statusLatched, nullCount       bool
	nullScheduled                  bool
	nullAt                         uint64
}

func New() *PIT {
	p := new(PIT)
	for i := range p.Channels {
		p.Channels[i].gate = true
	}
	return p
}

// New8254 shares all counter logic with the 8253 and enables Intel's independent
// count/status latches and NULL COUNT reporting. New retains 8253 decoding.
func New8254() *PIT {
	p := New()
	p.readBack = true
	return p
}

func decode(v uint16, bcd bool) uint32 {
	if !bcd {
		if v == 0 {
			return 65536
		}
		return uint32(v)
	}
	n := uint32(v&15) + 10*uint32(v>>4&15) + 100*uint32(v>>8&15) + 1000*uint32(v>>12&15)
	if n == 0 {
		return 10000
	}
	return n
}
func encode(n uint32, bcd bool) uint16 {
	if !bcd {
		return uint16(n)
	}
	n %= 10000
	return uint16(n%10 | n/10%10<<4 | n/100%10<<8 | n/1000%10<<12)
}

func (c *Counter) elapsed(now uint64) uint64 {
	if !c.running || now < c.start {
		return c.paused
	}
	return c.paused + now - c.start
}
func (c *Counter) Advance(now uint64) {
	if now < c.last {
		panic("i8253: clock moved backwards")
	}
	if c.nullScheduled && now >= c.nullAt {
		c.nullCount, c.nullScheduled = false, false
	}
	if c.pendingReload != 0 && c.loadAt <= now {
		reload, at := c.pendingReload, c.loadAt
		c.pendingReload = 0
		lowFirst := c.mode == 3 && c.Output(at-1)
		if c.mode == 1 {
			// GATE is sampled at the next CLK. A retrigger at terminal count
			// keeps OUT low; it does not insert a high glitch and another fall.
			c.Advance(at - 1)
			if !c.running || c.elapsed(at-1) >= uint64(c.reload) {
				c.Falling++
			}
			c.running = true
		} else {
			c.Advance(at)
			c.running = c.gate || c.mode == 5
		}
		c.reload, c.start, c.paused, c.derived = reload, at, 0, 0
		c.lowFirst = lowFirst
	}
	c.last = now
	if !c.programmed || !c.running || now < c.start {
		return
	}
	t, n := c.elapsed(now), uint64(c.reload)
	var falls uint64
	switch c.mode {
	case 2:
		if n > 1 && t >= n-1 {
			falls = (t-(n-1))/n + 1
		}
	case 3:
		high := (n + 1) / 2
		if c.lowFirst {
			high = n
		}
		if n > 1 && t >= high {
			falls = (t-high)/n + 1
		}
	case 4, 5:
		if t >= n {
			falls = 1
		}
	}
	if falls > c.derived {
		c.Falling += falls - c.derived
		c.derived = falls
	}
}
func (p *PIT) Advance(now uint64) {
	for i := range p.Channels {
		p.Channels[i].Advance(now)
	}
}

// NextEvent returns an absolute input-clock deadline after falling edges,
// or an earlier deferred reload. Call after Advance; the query is read-only.
// With falling=0 only a deferred reload matters. MaxUint64 means no event.
func (c *Counter) NextEvent(falling uint64) uint64 {
	next := uint64(sn.MaxUint64)
	if c.pendingReload != 0 {
		next = c.loadAt
	}
	if falling == 0 || !c.programmed || !c.running || falling > sn.MaxUint64-c.derived {
		return next
	}
	index, n := c.derived+falling, uint64(c.reload)
	var elapsed uint64
	switch c.mode {
	case 2, 3:
		if n <= 1 || index-1 > (sn.MaxUint64-n)/n {
			return next
		}
		elapsed = (index - 1) * n
		if c.mode == 2 {
			elapsed += n - 1
		} else {
			if c.lowFirst {
				elapsed += n
			} else {
				elapsed += (n + 1) / 2
			}
		}
	case 4, 5:
		if index != 1 {
			return next
		}
		elapsed = n
	default:
		return next
	}
	if elapsed < c.paused || elapsed-c.paused > sn.MaxUint64-c.start {
		return next
	}
	at := c.start + elapsed - c.paused
	if at > c.last {
		next = min(next, at)
	}
	return next
}

func (p *PIT) Control(v byte, now uint64) {
	p.ControlClocks(v, [3]uint64{now, now, now})
}

// ControlClocks applies one bus write when the channels have separate clock
// domains. In particular a broadcast read-back samples all counters at the
// same physical instant, without feeding one channel another channel's clock.
func (p *PIT) ControlClocks(v byte, clocks [3]uint64) {
	i := v >> 6
	if i == 3 {
		if p.readBack {
			for channel := range p.Channels {
				if v&(2<<channel) == 0 {
					continue
				}
				c := &p.Channels[channel]
				now := clocks[channel]
				c.Advance(now)
				if v&0x20 == 0 {
					c.latchCount(now)
				}
				if v&0x10 == 0 && !c.statusLatched {
					c.statusLatch = c.control
					if c.Output(now) {
						c.statusLatch |= 0x80
					}
					if c.nullCount {
						c.statusLatch |= 0x40
					}
					c.statusLatched = true
				}
			}
		}
		return
	} // illegal on 8253; this is not an 8254 read-back word
	now := clocks[i]
	c := &p.Channels[i]
	c.Advance(now)
	access := v >> 4 & 3
	if access == 0 {
		c.latchCount(now)
		return
	}
	c.mode = v >> 1 & 7
	c.lowFirst = false
	c.control = v & 0x3f
	c.nullCount, c.nullScheduled, c.statusLatched = true, false, false
	if c.mode >= 6 {
		c.mode -= 4
	}
	c.access = access
	c.bcd = v&1 != 0
	c.pendingReload = 0
	c.oneShotReload = 0
	c.programmed = false
	c.running = false
	c.writeHigh = false
	c.readHigh = false
	c.latched = false
	c.paused = 0
	c.derived = 0
}

func (c *Counter) latchCount(now uint64) {
	if !c.latched {
		c.latch = c.Value(now)
		c.latched, c.latchHigh = true, false
	}
}

func (c *Counter) scheduleNull(at uint64) { c.nullAt, c.nullScheduled = at, true }
func (p *PIT) Write(i int, v byte, now uint64) {
	if i < 0 || i > 2 {
		return
	}
	c := &p.Channels[i]
	c.Advance(now)
	var raw uint16
	switch c.access {
	case 1:
		raw = uint16(v)
	case 2:
		raw = uint16(v) << 8
	case 3:
		if !c.writeHigh {
			c.low = v
			if c.programmed && c.mode == 0 {
				c.paused = c.elapsed(now)
				c.running = false
			}
			c.writeHigh = true
			return
		}
		raw = uint16(c.low) | uint16(v)<<8
		c.writeHigh = false
	default:
		return
	}
	reload := decode(raw, c.bcd)
	c.nullCount, c.nullScheduled = true, false
	if c.mode == 1 || c.mode == 5 {
		// Intel 8253 p3-55: writing CR must not alter an active one-shot.
		// Only the next trigger transfers the latest complete CR into CE.
		c.oneShotReload = reload
		if !c.programmed {
			c.reload, c.paused = reload, 0
			c.programmed = true
		}
		if c.pendingReload != 0 {
			c.pendingReload = reload
			c.scheduleNull(c.loadAt)
		}
		return
	}
	if c.programmed && c.running && (c.mode == 2 || c.mode == 3) && now >= c.start {
		c.pendingReload = reload
		n, phase := uint64(c.reload), c.elapsed(now)%uint64(c.reload)
		boundary := n
		if c.mode == 3 {
			first := (n + 1) / 2
			if c.lowFirst {
				first = n / 2
			}
			if phase < first {
				boundary = first
			}
		}
		c.loadAt = now + boundary - phase
		c.scheduleNull(c.loadAt)
		return
	}
	if c.programmed {
		// Preserve the old CE until the next CLK transfers a complete CR.
		c.pendingReload, c.loadAt = reload, now+1
		c.scheduleNull(c.loadAt)
		return
	}
	c.reload = reload
	c.pendingReload = 0
	c.start = now + 1
	c.scheduleNull(c.start)
	c.paused = 0
	c.derived = 0
	c.programmed = true
	c.running = c.gate && c.mode != 1 && c.mode != 5
}
func (c *Counter) Value(now uint64) uint16 {
	c.Advance(now)
	if !c.programmed {
		return 0
	}
	t, n := c.elapsed(now), uint64(c.reload)
	var value uint64
	switch c.mode {
	case 2:
		value = n - t%n
	case 3:
		phase := t % n
		high := (n + 1) / 2
		if c.lowFirst {
			phase = (phase + high) % n
		}
		if phase < high {
			value = n - 2*phase
			if n&1 != 0 && phase > 0 {
				value++
			}
		} else {
			value = (n &^ 1) - 2*(phase-high)
		}
	default:
		modulus := uint64(65536)
		if c.bcd {
			modulus = 10000
		}
		value = (n + modulus - t%modulus) % modulus
	}
	return encode(uint32(value), c.bcd)
}
func (p *PIT) Read(i int, now uint64) byte {
	if i < 0 || i > 2 {
		return 255
	}
	c := &p.Channels[i]
	if p.readBack && c.statusLatched {
		c.Advance(now)
		c.statusLatched = false
		return c.statusLatch
	}
	value := c.Value(now)
	if c.latched {
		value = c.latch
	}
	high := c.readHigh
	if c.latched {
		high = c.latchHigh
	}
	var result byte
	switch c.access {
	case 2:
		result = byte(value >> 8)
	case 3:
		if high {
			result = byte(value >> 8)
		} else {
			result = byte(value)
		}
		if c.latched {
			c.latchHigh = !high
		} else {
			c.readHigh = !high
		}
	default:
		result = byte(value)
	}
	if c.latched && (c.access != 3 || high) {
		c.latched = false
	}
	return result
}
func (c *Counter) Output(now uint64) bool {
	c.Advance(now)
	if !c.programmed {
		return c.mode != 0
	}
	if !c.gate && (c.mode == 2 || c.mode == 3) {
		return true
	}
	t, n := c.elapsed(now), uint64(c.reload)
	switch c.mode {
	case 0:
		return now >= c.start && t >= n
	case 1:
		return !c.running || now >= c.start && t >= n
	case 2:
		return t%n != n-1
	case 3:
		phase := t % n
		if c.lowFirst {
			phase = (phase + (n+1)/2) % n
		}
		return phase < (n+1)/2
	case 4, 5:
		return t != n || !c.running
	}
	return true
}
func (c *Counter) Gate(high bool, now uint64) {
	c.Advance(now)
	if high == c.gate {
		return
	}
	was := c.gate
	c.gate = high
	if !c.programmed {
		return
	}
	if c.mode == 1 || c.mode == 5 {
		if !was && high {
			c.pendingReload, c.loadAt = c.oneShotReload, now+1
			c.scheduleNull(c.loadAt)
		}
		return
	}
	if c.mode == 0 || c.mode == 4 {
		c.paused = c.elapsed(now)
		c.start = now
		c.running = high
		return
	}
	if !was && high {
		if c.pendingReload != 0 {
			c.reload = c.pendingReload
			c.pendingReload = 0
		}
		c.start = now + 1
		c.lowFirst = false
		c.scheduleNull(c.start)
		c.paused = 0
		c.derived = 0
		c.running = true
	} else if c.mode == 2 || c.mode == 3 {
		c.running = false
		c.paused = 0
	}
}

// Period is an active periodic OUT clock, in input ticks. A stopped counter or
// a one-shot is not a running USART clock source.
func (c *Counter) Period() uint32 {
	if c.programmed && c.running && (c.mode == 2 || c.mode == 3) {
		return c.reload
	}
	return 0
}
