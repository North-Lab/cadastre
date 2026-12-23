package fuzztest

import (
	"bytes"
	"encoding/hex"
	"slices"
	"strings"
)

// RawName encodes a name whose labels may hold any byte.
func RawName(labels ...string) []byte {
	var b []byte
	for _, label := range labels {
		b = append(append(b, byte(len(label))), label...)
	}
	return append(b, 0)
}

// RawData is the data of a record as it is in a message.
type RawData struct {
	Type uint16
	Data []byte
}

// RecordData has examples of the data that upstreams send.
func RecordData() map[string]RawData {
	name := RawName("Ns", "Example")
	bytesOf := func(text string) []byte {
		b, err := hex.DecodeString(strings.ReplaceAll(text, " ", ""))
		if err != nil {
			panic(err)
		}
		return b
	}
	return map[string]RawData{
		"TXT with every byte": {16, append([]byte{255}, func() []byte {
			var b []byte
			for i := range 255 {
				b = append(b, byte(i+1))
			}
			return b
		}()...)},
		"empty TXT string": {16, []byte{0}},
		"NS":               {2, name},
		"SOA":              {6, slices.Concat(name, RawName("joe.north", "Example"), make([]byte, 20))},
		"RRSIG":            {46, slices.Concat(bytesOf("0001 0d 02 0000003c 68000000 67000000 1234"), name, bytes.Repeat([]byte{0xA5}, 64))},
		"NSEC":             {47, slices.Concat(name, bytesOf("0006 400000000003 0101 40"))},
		"NSEC3":            {50, bytesOf("01 01 0000 00 14 0102030405060708090a0b0c0d0e0f1011121314 0006 400000000002")},
		"NSEC3 with salt":  {50, bytesOf("01 00 000a 04 aabbccdd 14 0102030405060708090a0b0c0d0e0f1011121314 0001 40")},
		"DNSKEY":           {48, slices.Concat(bytesOf("0101 03 0d"), bytes.Repeat([]byte{0x5A}, 64))},
		"DS":               {43, slices.Concat(bytesOf("1234 0d 02"), bytes.Repeat([]byte{0x11}, 32))},
		"HTTPS":            {65, bytesOf("0001 00 0001 0006 02 6832 02 6833 0004 0004 c0000201 ff00 0003 010203")},
		"HTTPS with ECH":   {65, bytesOf("0001 00 0003 0002 01bb 0005 0004 00ff00ff")},
		"CAA":              {257, append([]byte{0, 5}, "issueletsencrypt.org; a=\"b\\c\""...)},
		"NAPTR":            {35, slices.Concat([]byte{0, 1, 0, 2, 1, 'u', 2, 'E', '\\', 3, '!', '"', '!'}, name)},
		"LOC":              {29, bytesOf("00 12 16 13 8b0d2c8c 7ff8fca5 00989680")},
		"an unknown type":  {64999, []byte{0, 1, 2, '.', '\\', '"', 0xFF}},
		"unknown, empty":   {64999, nil},
	}
}
