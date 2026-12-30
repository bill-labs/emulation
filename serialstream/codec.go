package serialstream

import (
	"encoding/binary"
	"errors"

	"go.one-one.info/emulation/byteport"
)

// Version 2: every record is [marker, source, length, payload..., pause, CRC8].
// Markers distinguish data from format/fault/reset records; payload is opaque.
// A connection starts with a version record. No auto-detection on raw lines.
const Version byte = 2

const (
	markerData byte = 0xd0 + iota
	markerFormat
	markerFault
	markerReset
	markerVersion
	markerGap
)

var ErrProtocol = errors.New("serialstream: invalid record or unsupported version")

func crc(data []byte) byte {
	var c byte
	for _, b := range data {
		c ^= b
		for range 8 {
			if c&0x80 != 0 {
				c = c<<1 ^ 7
			} else {
				c <<= 1
			}
		}
	}
	return c
}
func record(dst []byte, marker, source byte, data []byte, pause byte) []byte {
	start := len(dst)
	dst = append(dst, marker, source, byte(len(data)))
	dst = append(dst, data...)
	dst = append(dst, pause)
	return append(dst, crc(dst[start:]))
}

type Encoder struct {
	hello  bool
	epochs [256]bool
	slots  [256]uint64
	known  [256]bool
}

// Append emits configuration on first use and on rate changes, so a newly
// attached destination never needs another peer's decoder history.
func (e *Encoder) Append(dst []byte, f Frame) []byte {
	if !e.hello {
		dst = record(dst, markerVersion, 0, []byte{'S', 'C', Version}, 0)
		e.hello = true
	}
	if f.Reset {
		e.epochs[f.Source] = true
		return record(dst, markerReset, f.Source, nil, 0)
	}
	if !e.epochs[f.Source] {
		dst = record(dst, markerReset, f.Source, nil, 0)
		e.epochs[f.Source] = true
	}
	if f.PauseTicks != 0 {
		var data [8]byte
		binary.LittleEndian.PutUint64(data[:], f.PauseTicks)
		return record(dst, markerGap, f.Source, data[:], 0)
	}
	if !e.known[f.Source] || e.slots[f.Source] != f.Slot {
		var data [8]byte
		binary.LittleEndian.PutUint64(data[:], f.Slot)
		dst = record(dst, markerFormat, f.Source, data[:], 0)
		e.slots[f.Source], e.known[f.Source] = f.Slot, true
	}
	if f.Faults != 0 {
		valid := byte(0)
		if f.Valid {
			valid = 1
		}
		return record(dst, markerFault, f.Source, []byte{byte(f.Faults), valid, f.Data[0]}, f.Pause)
	}
	return record(dst, markerData, f.Source, f.Data[:f.Count], f.Pause)
}

type Decoder struct {
	data  [260]byte
	count int
	hello bool
	slots [256]uint64
	known [256]bool
	err   error
}

// Feed accepts arbitrary stream segmentation. CRC is checked before emit.
// Corruption fails closed until the connection is explicitly reset; scanning
// for marker bytes could silently turn damaged payload into valid traffic.
func (d *Decoder) Feed(data []byte, emit func(Frame)) error {
	if d.err != nil {
		return d.err
	}
	for _, b := range data {
		d.data[d.count] = b
		d.count++
		if d.count < 3 || d.count < int(d.data[2])+5 {
			continue
		}
		if err := d.decode(emit); err != nil {
			d.err = err
			return err
		}
		d.count = 0
	}
	return nil
}
func (d *Decoder) decode(emit func(Frame)) error {
	b := d.data[:d.count]
	if crc(b[:len(b)-1]) != b[len(b)-1] {
		return ErrProtocol
	}
	m, id, n, pause := b[0], b[1], int(b[2]), b[len(b)-2]
	data := b[3 : 3+n]
	if !d.hello {
		if m != markerVersion || id != 0 || n != 3 || string(data) != string([]byte{'S', 'C', Version}) || pause != 0 {
			return ErrProtocol
		}
		d.hello = true
		return nil
	}
	f := Frame{Source: id, Slot: d.slots[id], Pause: pause}
	switch m {
	case markerFormat:
		if n != 8 || pause != 0 {
			return ErrProtocol
		}
		d.slots[id], d.known[id] = binary.LittleEndian.Uint64(data), true
		return nil
	case markerGap:
		if n != 8 || pause != 0 {
			return ErrProtocol
		}
		f.PauseTicks = binary.LittleEndian.Uint64(data)
		if f.PauseTicks == 0 {
			return ErrProtocol
		}
	case markerReset:
		if n != 0 || pause != 0 {
			return ErrProtocol
		}
		f.Reset = true
	case markerData:
		if !d.known[id] || pause != 0 && f.Slot == 0 {
			return ErrProtocol
		}
		f.Count = byte(n)
		copy(f.Data[:], data)
	case markerFault:
		if !d.known[id] || pause != 0 && f.Slot == 0 || n != 3 || data[0] == 0 || data[0]&^15 != 0 || data[1] > 1 {
			return ErrProtocol
		}
		f.Faults = byteport.Faults(data[0])
		f.Valid = data[1] != 0
		f.Data[0] = data[2]
	default:
		return ErrProtocol
	}
	emit(f)
	return nil
}
