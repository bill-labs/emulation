package fatfs

// SPDX-License-Identifier: GPL-3.0-or-later

import "go.one-one.info/oem"

type oemCodec interface {
	Codepage() uint32
	Decode([]byte) ([]byte, error)
	Encode([]byte) ([]byte, error)
}

func oemEncoding(codepage uint32) (oemCodec, error) {
	return oem.Lookup(codepage)
}
