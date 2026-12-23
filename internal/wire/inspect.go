package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/deleg"
)

// A name has at most 127 labels, and each needs no more than one pointer.
const maxPointers = 127

var errMalformed = errors.New("malformed message")

// checkNames refuses a raw message that has a name with a dot inside a label.
// miekg/dns has no escapes, so it would decode such a name to the same string
// as a different name (ADR 0001). It does escape the dots of a mailbox, but not
// the backslashes, so there a backslash is what makes two names look the same.
func checkNames(message []byte) error {
	if len(message) < dns.MsgHeaderSize {
		return errMalformed
	}
	questions := binary.BigEndian.Uint16(message[4:])
	records := 0
	for section := 6; section < dns.MsgHeaderSize; section += 2 {
		records += int(binary.BigEndian.Uint16(message[section:]))
	}
	r := rawReader{message: message, offset: dns.MsgHeaderSize}
	for range questions {
		r.name()
		r.skip(4)
		if r.err != nil {
			return r.err
		}
	}
	for range records {
		r.record()
		if r.err != nil {
			return r.err
		}
	}
	return nil
}

// usesEDNS reports whether a raw message has an OPT record, also when the message has a
// mistake that keeps the library from decoding it.
func usesEDNS(message []byte) bool {
	if len(message) < dns.MsgHeaderSize {
		return false
	}
	r := rawReader{message: message, offset: dns.MsgHeaderSize}
	for range binary.BigEndian.Uint16(message[4:]) {
		r.skipName()
		r.skip(4)
		if r.err != nil {
			return false
		}
	}
	for r.err == nil {
		r.skipName()
		recordType := r.number(2)
		r.skip(6)
		r.skip(r.number(2))
		if r.err == nil && recordType == int(dns.TypeOPT) {
			return true
		}
	}
	return false
}

// rawReader steps through a message. After an error it does nothing more.
type rawReader struct {
	message []byte
	offset  int
	err     error
}

func (r *rawReader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *rawReader) skip(n int) {
	if r.err == nil && n > len(r.message)-r.offset {
		r.fail(errMalformed)
	}
	if r.err == nil {
		r.offset += n
	}
}

func (r *rawReader) number(size int) int {
	start := r.offset
	r.skip(size)
	if r.err != nil {
		return 0
	}
	value := 0
	for _, b := range r.message[start:r.offset] {
		value = value<<8 | int(b)
	}
	return value
}

// skipName does not look at what the labels or a pointer have.
func (r *rawReader) skipName() {
	for r.err == nil {
		switch length := r.number(1); {
		case length == 0:
			return
		case length > maxLabelLength:
			r.skip(1)
			return
		default:
			r.skip(length)
		}
	}
}

func (r *rawReader) name() { r.nameWithout('.', errDotInLabel) }

func (r *rawReader) mailbox() { r.nameWithout('\\', errBackslashInMailbox) }

func (r *rawReader) nameWithout(refused byte, reason error) {
	if r.err != nil {
		return
	}
	position, segment, length, pointers := r.offset, r.offset, 1, 0
	for {
		if position >= len(r.message) {
			r.fail(errMalformed)
			return
		}
		c := int(r.message[position])
		switch {
		case c == 0:
			if pointers == 0 {
				r.offset = position + 1
			}
			return
		case c <= maxLabelLength:
			end := position + 1 + c
			length += 1 + c
			if end > len(r.message) || length > maxNameLength {
				r.fail(errMalformed)
				return
			}
			if bytes.IndexByte(r.message[position+1:end], refused) >= 0 {
				r.fail(reason)
				return
			}
			position = end
		case c >= 0xC0 && position+1 < len(r.message):
			if pointers == 0 {
				r.offset = position + 2
			}
			target := (c&0x3F)<<8 | int(r.message[position+1])
			// Each pointer goes further back than the last, so this ends. The
			// limit on their number makes it end soon.
			if pointers++; target >= segment || pointers > maxPointers {
				r.fail(errMalformed)
				return
			}
			position, segment = target, target
		default:
			r.fail(errMalformed)
			return
		}
	}
}

func (r *rawReader) record() {
	r.name()
	recordType := uint16(r.number(2))
	r.skip(6)
	size := r.number(2)
	start := r.offset
	r.skip(size)
	if r.err != nil || size == 0 {
		return
	}
	data := rawReader{message: r.message[:r.offset], offset: start}
	data.namesInData(recordType)
	r.err = data.err
}

// namesInData checks the names in a record's data, for every type that
// miekg/dns decodes names from.
func (r *rawReader) namesInData(recordType uint16) {
	const (
		gatewayIsName       = 3
		reportChannelOption = 18
	)
	switch recordType {
	case dns.TypeNS, dns.TypeMD, dns.TypeMF, dns.TypeCNAME, dns.TypeMB, dns.TypePTR,
		dns.TypeNSAPPTR, dns.TypeNXT, dns.TypeDNAME, dns.TypeNSEC, dns.TypeTKEY, dns.TypeTSIG:
		r.name()
	case dns.TypeMG, dns.TypeMR:
		r.mailbox()
	case dns.TypeMINFO:
		r.mailbox()
		r.mailbox()
	case dns.TypeRP:
		r.mailbox()
		r.name()
	case dns.TypeTALINK:
		r.name()
		r.name()
	case dns.TypeSOA:
		r.name()
		r.mailbox()
	case dns.TypeMX, dns.TypeAFSDB, dns.TypeRT, dns.TypeKX, dns.TypeLP, dns.TypeSVCB, dns.TypeHTTPS:
		r.skip(2)
		r.name()
	case dns.TypePX:
		r.skip(2)
		r.name()
		r.name()
	case dns.TypeDSYNC:
		r.skip(5)
		r.name()
	case dns.TypeSRV:
		r.skip(6)
		r.name()
	case dns.TypeSIG, dns.TypeRRSIG:
		r.skip(18)
		r.name()
	case dns.TypeNAPTR:
		r.skip(4)
		for range 3 {
			r.skip(r.number(1))
		}
		r.name()
	case dns.TypeIPSECKEY:
		r.skip(1)
		gateway := r.number(1)
		r.skip(1)
		if gateway == gatewayIsName {
			r.name()
		}
	case dns.TypeAMTRELAY:
		r.skip(1)
		if r.number(1)&0x7F == gatewayIsName {
			r.name()
		}
	case dns.TypeHIP:
		identity := r.number(1)
		r.skip(1)
		key := r.number(2)
		r.skip(identity + key)
		for r.err == nil && r.offset < len(r.message) {
			r.name()
		}
	case dns.TypeOPT:
		r.namesInOptions(reportChannelOption)
	case dns.TypeDELEG, dns.TypeDELEGPARAM:
		r.namesInOptions(deleg.KeyServerName, deleg.KeyIncludeDelegParam)
	}
}

// namesInOptions checks a list of options, of which those with the given codes
// hold names. Such a name cannot point out of its option.
func (r *rawReader) namesInOptions(codes ...uint16) {
	for r.err == nil && r.offset < len(r.message) {
		code, size := r.number(2), r.number(2)
		start := r.offset
		r.skip(size)
		if r.err != nil || !slices.Contains(codes, uint16(code)) {
			continue
		}
		option := rawReader{message: r.message[start:r.offset]}
		for option.err == nil && option.offset < len(option.message) {
			option.name()
		}
		r.err = option.err
	}
}
