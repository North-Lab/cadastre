package test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"hash"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// These helpers write and read updates (RFC 2136) and signatures (RFC 8945) by
// hand, so that they do not repeat a mistake of the server's DNS library.

const (
	typeTSIG   = 250
	classNONE  = 254
	classANY   = 255
	opUpdate   = 5 << 11
	opMask     = 15 << 11
	isResponse = 1 << 15

	codeSuccess     = 0
	codeFormErr     = 1
	codeNXDomain    = 3
	codeNotImp      = 4
	codeRefused     = 5
	codeYXDomain    = 6
	codeYXRRSet     = 7
	codeNXRRSet     = 8
	codeNotAuth     = 9
	codeNotZone     = 10
	codeBadSig      = 16
	codeBadKey      = 17
	codeBadTime     = 18
	codeBadTrunc    = 22
	noSignatureCode = -1
)

var hashes = map[string]func() hash.Hash{
	"hmac-sha256": sha256.New, "hmac-sha384": sha512.New384, "hmac-sha512": sha512.New, "hmac-sha1": sha1.New,
}

func rawName(name string) []byte {
	if name == "." {
		return []byte{0}
	}
	var raw []byte
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		raw = append(append(raw, byte(len(label))), label...)
	}
	return append(raw, 0)
}

// rawRR is a record of an update, whose class and TTL say what it means.
type rawRR struct {
	name       string
	recordType dnsmessage.Type
	class      uint16
	ttl        uint32
	data       string
}

func (r rawRR) pack() []byte {
	b := binary.BigEndian.AppendUint16(rawName(r.name), uint16(r.recordType))
	b = binary.BigEndian.AppendUint16(b, r.class)
	b = binary.BigEndian.AppendUint32(b, r.ttl)
	b = binary.BigEndian.AppendUint16(b, uint16(len(r.data)))
	return append(b, r.data...)
}

func ipv4(last byte) string { return string([]byte{192, 0, 2, last}) }

func text(s string) string { return string(append([]byte{byte(len(s))}, s...)) }

func addA(name string, last byte) rawRR { return rawRR{name, dnsmessage.TypeA, 1, 300, ipv4(last)} }

func addTXT(name, value string) rawRR {
	return rawRR{name, dnsmessage.TypeTXT, 1, 300, text(value)}
}

func addCNAME(name, target string) rawRR {
	return rawRR{name, dnsmessage.TypeCNAME, 1, 300, string(rawName(target))}
}

func deleteA(name string, last byte) rawRR {
	return rawRR{name, dnsmessage.TypeA, classNONE, 0, ipv4(last)}
}

func deleteSet(name string, recordType dnsmessage.Type) rawRR {
	return rawRR{name, recordType, classANY, 0, ""}
}

func deleteName(name string) rawRR { return deleteSet(name, dnsmessage.TypeALL) }

// These are prerequisites. A record set that exists is written as deleteSet is.
func nameExists(name string) rawRR { return deleteName(name) }

func nameIsAbsent(name string) rawRR {
	return rawRR{name, dnsmessage.TypeALL, classNONE, 0, ""}
}

func setIsAbsent(name string, recordType dnsmessage.Type) rawRR {
	return rawRR{name, recordType, classNONE, 0, ""}
}

func holdsA(name string, last byte) rawRR { return rawRR{name, dnsmessage.TypeA, 1, 0, ipv4(last)} }

// lastID gives each message its own ID. Without it, two equal updates in one
// second would be the same message, which is a replay.
var lastID atomic.Uint32

type rawUpdate struct {
	zone          string
	zoneType      dnsmessage.Type
	zoneClass     uint16
	prerequisites []rawRR
	steps         []rawRR
}

func updateOf(zone string, steps ...rawRR) rawUpdate { return rawUpdate{zone: zone, steps: steps} }

func (u rawUpdate) after(prerequisites ...rawRR) rawUpdate {
	u.prerequisites = prerequisites
	return u
}

func (u rawUpdate) pack() []byte {
	if u.zoneType == 0 {
		u.zoneType = dnsmessage.TypeSOA
	}
	if u.zoneClass == 0 {
		u.zoneClass = 1
	}
	var b []byte
	for _, n := range []int{int(uint16(lastID.Add(1))), opUpdate, 1, len(u.prerequisites), len(u.steps), 0} {
		b = binary.BigEndian.AppendUint16(b, uint16(n))
	}
	b = append(b, rawName(u.zone)...)
	b = binary.BigEndian.AppendUint16(b, uint16(u.zoneType))
	b = binary.BigEndian.AppendUint16(b, u.zoneClass)
	for _, records := range [][]rawRR{u.prerequisites, u.steps} {
		for _, r := range records {
			b = append(b, r.pack()...)
		}
	}
	return b
}

// signer is the client's side of an update key.
type signer struct {
	name, algorithm string
	secret          []byte
	// sentAlgorithm is what the message says, if not the algorithm.
	sentAlgorithm string
	at            time.Time
	macSize       int
}

func testSecret(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

func signerOf(name, algorithm, secret string) signer {
	decoded, err := base64.StdEncoding.DecodeString(secret)
	if err != nil {
		panic(err)
	}
	return signer{name: name, algorithm: algorithm, secret: decoded}
}

func (s signer) mac(parts ...[]byte) []byte {
	mac := hmac.New(hashes[s.algorithm], s.secret)
	for _, part := range parts {
		mac.Write(part)
	}
	return mac.Sum(nil)
}

func appendTime(b []byte, at uint64) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(at>>32))
	return binary.BigEndian.AppendUint32(b, uint32(at))
}

// variables are what a MAC covers beside the message (RFC 8945, section 4.3.3).
func variables(name, algorithm string, at uint64, fudge, code uint16, other []byte) []byte {
	b := rawName(strings.ToLower(name))
	b = binary.BigEndian.AppendUint16(b, classANY)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = append(b, rawName(strings.ToLower(algorithm))...)
	b = appendTime(b, at)
	b = binary.BigEndian.AppendUint16(b, fudge)
	b = binary.BigEndian.AppendUint16(b, code)
	b = binary.BigEndian.AppendUint16(b, uint16(len(other)))
	return append(b, other...)
}

func (s signer) sign(message []byte) (signed, mac []byte) {
	const fudge = 300
	if s.at.IsZero() {
		s.at = time.Now()
	}
	if s.sentAlgorithm == "" {
		s.sentAlgorithm = s.algorithm
	}
	at := uint64(s.at.Unix())
	mac = s.mac(message, variables(s.name, s.sentAlgorithm, at, fudge, 0, nil))
	if s.macSize > 0 {
		mac = mac[:s.macSize]
	}
	data := appendTime(rawName(s.sentAlgorithm), at)
	data = binary.BigEndian.AppendUint16(data, fudge)
	data = binary.BigEndian.AppendUint16(data, uint16(len(mac)))
	data = append(data, mac...)
	data = append(data, message[:2]...)
	data = append(data, 0, 0, 0, 0)
	signed = append(bytes.Clone(message), rawRR{s.name, typeTSIG, classANY, 0, string(data)}.pack()...)
	signed[11]++
	return signed, mac
}

// updateAnswer is what a response says. The signatureCode is noSignatureCode if
// it has no TSIG record.
type updateAnswer struct {
	code, signatureCode int
	signed              bool
	serverTime          time.Time
}

// exchange sends a message whose signature has that MAC, and checks the
// response's signature, if it has one.
func (s signer) exchange(t *testing.T, node *harness.Node, network string, request, requestMAC []byte) updateAnswer {
	t.Helper()
	packet := exchange(t, network, node.DNSAddresses[0], request)
	flags := binary.BigEndian.Uint16(packet[2:])
	if !bytes.Equal(packet[:2], request[:2]) || flags&isResponse == 0 || flags&opMask != binary.BigEndian.Uint16(request[2:])&opMask {
		t.Errorf("the response has the header %x", packet[:12])
	}
	answer, _ := s.checkSigned(t, packet, requestMAC, false)
	return answer
}

// checkSigned reads the code and the signature of a response, and checks that
// signature if it has one. The previous MAC is that of the request, or that of
// the message before this one if it follows another (RFC 8945, section 5.3.1).
func (s signer) checkSigned(t *testing.T, packet, previousMAC []byte, follows bool) (updateAnswer, []byte) {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(packet); err != nil {
		t.Fatalf("the response cannot be read: %v", err)
	}
	answer := updateAnswer{code: int(m.RCode), signatureCode: noSignatureCode}
	if len(m.Additionals) == 0 {
		return answer, nil
	}
	last := m.Additionals[len(m.Additionals)-1]
	body, ok := last.Body.(*dnsmessage.UnknownResource)
	if !ok || last.Header.Type != typeTSIG {
		t.Fatalf("the last record of the response is %+v", last)
	}
	// Neither side compresses the names in a TSIG record.
	algorithmSize := bytes.IndexByte(body.Data, 0) + 1
	algorithm, rest := body.Data[:algorithmSize], body.Data[algorithmSize:]
	at := uint64(binary.BigEndian.Uint16(rest))<<32 | uint64(binary.BigEndian.Uint32(rest[2:]))
	fudge, macSize := binary.BigEndian.Uint16(rest[6:]), int(binary.BigEndian.Uint16(rest[8:]))
	mac, rest := rest[10:10+macSize], rest[10+macSize:]
	code, other := binary.BigEndian.Uint16(rest[2:]), rest[6:]
	answer.signatureCode = int(code)
	if len(other) == 6 {
		answer.serverTime = time.Unix(int64(binary.BigEndian.Uint16(other))<<32|int64(binary.BigEndian.Uint32(other[2:])), 0)
	}
	if macSize == 0 {
		return answer, nil
	}
	answer.signed = true
	unsigned := bytes.Clone(packet[:startOfLastRecord(packet)])
	unsigned[11]--
	var name strings.Builder
	for i := 0; algorithm[i] != 0; i += int(algorithm[i]) + 1 {
		name.Write(algorithm[i+1 : i+1+int(algorithm[i])])
		name.WriteByte('.')
	}
	covered := variables(last.Header.Name.String(), name.String(), at, fudge, code, other)
	if follows {
		covered = binary.BigEndian.AppendUint16(appendTime(nil, at), fudge)
	}
	want := s.mac(binary.BigEndian.AppendUint16(nil, uint16(len(previousMAC))), previousMAC, unsigned, covered)
	if !bytes.Equal(mac, want) {
		t.Errorf("the response has the wrong signature %x, want %x", mac, want)
	}
	return answer, mac
}

// startOfLastRecord reads a message that has been read before.
func startOfLastRecord(packet []byte) int {
	count := func(at int) int { return int(binary.BigEndian.Uint16(packet[at:])) }
	offset, last := 12, 0
	skipName := func() {
		for packet[offset] != 0 {
			if packet[offset]&0xC0 == 0xC0 {
				offset += 2
				return
			}
			offset += int(packet[offset]) + 1
		}
		offset++
	}
	for range count(4) {
		skipName()
		offset += 4
	}
	for range count(6) + count(8) + count(10) {
		last = offset
		skipName()
		offset += 10 + count(offset+8)
	}
	return last
}

func (s signer) send(t *testing.T, node *harness.Node, network string, u rawUpdate) updateAnswer {
	t.Helper()
	packet, mac := s.sign(u.pack())
	return s.exchange(t, node, network, packet, mac)
}

// update sends an update over TCP and requires a signed answer with the code.
func (s signer) update(t *testing.T, node *harness.Node, what string, u rawUpdate, code int) {
	t.Helper()
	if got, want := s.send(t, node, "tcp", u), (updateAnswer{code: code, signed: true}); got != want {
		t.Errorf("%s: the update answered %+v, want %+v", what, got, want)
	}
}

func createUpdateKey(t *testing.T, node *harness.Node, wanted client.NewUpdateKey) (client.UpdateKey, signer) {
	t.Helper()
	if wanted.Secret == "" {
		wanted.Secret = testSecret(1)
	}
	if wanted.Algorithm == nil {
		wanted.Algorithm = new(client.NewUpdateKeyAlgorithm("hmac-sha256"))
	}
	response, err := node.AdminClient().CreateUpdateKeyWithResponse(t.Context(), wanted)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating the update key %s answered %s: %s", wanted.Name, response.Status(), response.Body)
	}
	return *response.JSON201, signerOf(wanted.Name, string(*wanted.Algorithm), wanted.Secret)
}
