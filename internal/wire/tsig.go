package wire

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"
	"time"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
)

const (
	responseFudge = 300
	// What RFC 8945, section 5.2.2.1, allows a MAC to be cut to at least.
	minMACSize = 10
)

// Algorithm is how a TSIG key signs. Older ones than these are not supported.
type Algorithm string

const (
	HMACSHA256 Algorithm = "hmac-sha256"
	HMACSHA384 Algorithm = "hmac-sha384"
	HMACSHA512 Algorithm = "hmac-sha512"
)

var hashes = map[Algorithm]func() hash.Hash{HMACSHA256: sha256.New, HMACSHA384: sha512.New384, HMACSHA512: sha512.New}

func (a Algorithm) Check() error {
	if hashes[a] == nil {
		return fmt.Errorf("the algorithm is %q, and must be %s, %s or %s", a, HMACSHA256, HMACSHA384, HMACSHA512)
	}
	return nil
}

// Key is a TSIG key.
type Key struct {
	// ID and Version are the Updater's own, to tell which secret was checked.
	ID        string
	Version   int64
	Algorithm Algorithm
	Secret    []byte
}

// signer signs and checks messages for the library.
type signer struct{ key Key }

func (s signer) Key() []byte { return s.key.Secret }

func (s signer) Sign(_ *dns.TSIG, message []byte, _ dns.TSIGOption) ([]byte, error) {
	mac := hmac.New(hashes[s.key.Algorithm], s.key.Secret)
	mac.Write(message)
	return mac.Sum(nil), nil
}

func (s signer) Verify(t *dns.TSIG, message []byte, options dns.TSIGOption) error {
	want, _ := s.Sign(t, message, options)
	got, err := hex.DecodeString(t.MAC)
	if err != nil || len(got) == 0 || len(got) > len(want) || !hmac.Equal(got, want[:len(got)]) {
		return dns.ErrSig
	}
	return nil
}

func signatureOf(m *dns.Msg) *dns.TSIG {
	for _, rr := range m.Pseudo {
		if t, ok := rr.(*dns.TSIG); ok {
			return t
		}
	}
	return nil
}

// verify checks a message that has a signature, in the order of RFC 8945,
// section 5.2. The code is Success or what to answer.
func verify(m *dns.Msg, t *dns.TSIG, key Key) Code {
	t.Algorithm = string(Name(t.Algorithm).Key())
	if strings.TrimSuffix(t.Algorithm, ".") != string(key.Algorithm) {
		return BadKey
	}
	fullSize, size := hashes[key.Algorithm]().Size(), int(t.MACSize)
	if size > fullSize || size < max(minMACSize, fullSize/2) {
		return FormatError
	}
	err := dns.TSIGVerify(m, signer{key}, &dns.TSIGOption{})
	switch {
	case errors.Is(err, dns.ErrTime):
		return BadTime
	case err != nil:
		return BadSignature
	case size < fullSize:
		return BadTruncation
	}
	return Success
}

// responseSignature returns the TSIG record for the response to a request that
// has the record t. The MAC is still to come.
func responseSignature(t *dns.TSIG, code Code) *dns.TSIG {
	now := uint64(time.Now().Unix())
	answer := rdata.TSIG{Algorithm: t.Algorithm, TimeSigned: now, Fudge: responseFudge, OrigID: t.OrigID}
	if code.IsAboutSignature() {
		answer.Error = uint16(code)
		answer.TimeSigned = t.TimeSigned
	}
	if code == BadTime {
		// The server's own time, in 48 bits (RFC 8945, section 5.2.3).
		answer.OtherLen, answer.OtherData = 6, fmt.Sprintf("%012x", now)
	}
	return &dns.TSIG{Hdr: dns.Header{Name: t.Hdr.Name, Class: dns.ClassANY}, TSIG: answer}
}

// IsAboutSignature reports whether the code goes in the TSIG record, beside
// NOTAUTH in the header.
func (c Code) IsAboutSignature() bool {
	return c == BadKey || c == BadSignature || c == BadTime || c == BadTruncation
}
