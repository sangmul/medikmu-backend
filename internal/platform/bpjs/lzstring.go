package bpjs

import (
	"errors"
	"strings"
	"unicode/utf16"
)

const uriAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+-$"

var errLZ = errors.New("bpjs: malformed compressed response")

// decompressURI is LZString.decompressFromEncodedURIComponent: BPJS compresses every response body with it before encrypting.
func decompressURI(in string) (string, error) {
	in = strings.ReplaceAll(in, " ", "+")
	if in == "" {
		return "", nil
	}
	index := map[rune]int{}
	for i, c := range uriAlphabet {
		index[c] = i
	}
	src := []rune(in)
	next := func(i int) int { // out of range reads as zero bits, as in the reference implementation
		if i >= len(src) {
			return 0
		}
		return index[src[i]]
	}
	const reset = 32
	val, position, pos := next(0), reset, 1
	readBits := func(n int) int {
		bits := 0
		for power := 1; power != 1<<n; power <<= 1 {
			if val&position != 0 {
				bits |= power
			}
			position >>= 1
			if position == 0 {
				position, val = reset, next(pos)
				pos++
			}
		}
		return bits
	}
	dict := [][]uint16{{0}, {1}, {2}}
	enlarge, numBits := 4, 3
	var first []uint16
	switch readBits(2) {
	case 0:
		first = []uint16{uint16(readBits(8) & 0xFFFF)}
	case 1:
		first = []uint16{uint16(readBits(16) & 0xFFFF)}
	default:
		return "", nil
	}
	dict = append(dict, first)
	w := first
	out := append([]uint16(nil), first...)
	for {
		if pos > len(src) {
			return "", errLZ
		}
		c := readBits(numBits)
		switch c {
		case 0:
			dict = append(dict, []uint16{uint16(readBits(8) & 0xFFFF)})
			c = len(dict) - 1
			enlarge--
		case 1:
			dict = append(dict, []uint16{uint16(readBits(16) & 0xFFFF)})
			c = len(dict) - 1
			enlarge--
		case 2:
			return string(utf16.Decode(out)), nil
		}
		if enlarge == 0 {
			enlarge = 1 << numBits
			numBits++
		}
		var entry []uint16
		switch {
		case c < len(dict):
			entry = dict[c]
		case c == len(dict):
			entry = append(append([]uint16(nil), w...), w[0])
		default:
			return "", errLZ
		}
		out = append(out, entry...)
		dict = append(dict, append(append([]uint16(nil), w...), entry[0]))
		enlarge--
		w = entry
		if enlarge == 0 {
			enlarge = 1 << numBits
			numBits++
		}
		if len(out) > 4<<20 {
			return "", errLZ
		}
	}
}
