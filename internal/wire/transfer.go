package wire

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"codeberg.org/miekg/dns"
)

// transferMessageSize is about how large the messages of a transfer get. Names
// further on could not be compressed, because a pointer reaches no more than this.
const transferMessageSize = 16 << 10

// maxTransfers is how many can be under way at once on one address, each with a
// list of the zone's records.
const maxTransfers = 32

// Transferrer gives the zones that clients ask for with AXFR (RFC 5936) or IXFR
// (RFC 1995).
type Transferrer interface {
	Keys
	// Transfer returns every record of one version of a zone, with the SOA record
	// at both ends. The code is Success or what to answer.
	Transfer(Transfer) ([]Record, Code)
}

// Transfer is a request with a good signature.
type Transfer struct {
	Client  netip.Addr
	KeyName Name
	Key     Key
	Zone    Name
}

var errRecordTooLarge = errors.New("a record does not fit in one message with its signature")

func asksForTransfer(m *dns.Msg) bool {
	t := questionType(m.Question[0])
	return t == TypeAXFR || t == TypeIXFR
}

func (s *server) serveTransfer(ctx context.Context, w dns.ResponseWriter, m *dns.Msg, limit int) {
	r, ok := s.authenticate(w, m, s.transfers, limit)
	if !ok {
		return
	}
	question := m.Question[0]
	isIncremental := questionType(question) == TypeIXFR
	stream, isStream := w.Conn().(*halfCloseConn)
	held, hasSOA := heldSOA(m)
	switch {
	case question.Header().Class != dns.ClassINET:
		s.refuse(r, s.transfers, NotAuthoritative)
		return
	case isIncremental && !hasSOA:
		s.refuse(r, s.transfers, FormatError)
		return
	case !isIncremental && !isStream:
		s.refuse(r, s.transfers, Refused)
		return
	}
	if isStream {
		end := stream.startTransfer()
		defer end()
	}
	select {
	case s.sending <- struct{}{}:
		defer func() { <-s.sending }()
	default:
		if s.tooMany.Allows(time.Now()) {
			s.log.Warn("too many zone transfers are under way", "client", r.client.Unmap().String(), "key", string(r.keyName))
		}
		s.replySigned(r, Response{Code: ServerFailure})
		return
	}
	records, code := s.transfers.Transfer(Transfer{Client: r.client, KeyName: r.keyName, Key: r.key, Zone: Name(question.Header().Name)})
	if code != Success {
		s.replySigned(r, Response{Code: code})
		return
	}
	// The SOA record alone says that the client has this version already or, over
	// UDP, that it has to ask over TCP (RFC 1995, sections 2 and 4).
	if isIncremental && (!isStream || isCurrent(held, records[0])) {
		s.replySigned(r, Response{Authoritative: true, Answer: records[:1]})
		return
	}
	s.sendTransfer(ctx, stream, r, records)
}

// heldSOA returns the SOA record of the version that the client of an IXFR has.
func heldSOA(m *dns.Msg) (*dns.SOA, bool) {
	if len(m.Ns) != 1 {
		return nil, false
	}
	soa, ok := m.Ns[0].(*dns.SOA)
	return soa, ok && Name(soa.Hdr.Name).Key() == Name(m.Question[0].Header().Name).Key()
}

// isCurrent compares serial numbers as RFC 1982 does.
func isCurrent(held *dns.SOA, latest Record) bool {
	return int32(held.Serial-latest.Data.rr.(*dns.SOA).Serial) >= 0
}

// sendTransfer signs every message, each with the MAC of the one before it (RFC
// 8945, section 5.3.1). Once it has started, it can report an error only by
// closing the connection.
func (s *server) sendTransfer(ctx context.Context, stream *halfCloseConn, r signedRequest, records []Record) {
	m := r.m
	zone := m.Question[0].Header().Name
	if room := r.roomInMessage(); slices.ContainsFunc(records, func(record Record) bool { return record.size() > room }) {
		s.log.Error("a zone transfer failed", "zone", zone, "key", string(r.keyName), "error", errRecordTooLarge)
		s.replySigned(r, Response{Code: ServerFailure})
		return
	}
	// A client that stops reading must not keep the node from stopping.
	defer context.AfterFunc(ctx, func() { stream.breakOff() })()

	becomeResponse(m)
	fill(m, Response{Authoritative: true})
	options := dns.TSIGOption{RequestMAC: r.signature.MAC}
	for len(records) > 0 {
		n := countForMessage(records)
		m.Answer, records = toRRs(records[:n]), records[n:]
		if err := r.sign(m, Success, &options); err != nil {
			s.log.Error("a zone transfer broke off", "zone", zone, "key", string(r.keyName), "error", fmt.Errorf("packing a message: %w", err))
			stream.breakOff()
			return
		}
		if len(records) > 0 {
			stream.expectAnotherReply()
		}
		if _, err := m.WriteTo(r.w); err != nil {
			if ctx.Err() == nil && s.brokeOff.Allows(time.Now()) {
				s.log.Warn("a zone transfer broke off", "client", r.client.Unmap().String(), "zone", zone, "key", string(r.keyName), "error", err)
			}
			return
		}
		options.TimersOnly = true
		m.Question = nil // Only the first message needs it (RFC 5936, section 2.2.1).
	}
}

// countForMessage returns how many of the records go in the next message, which
// is at least one.
func countForMessage(records []Record) int {
	size := 0
	for i, record := range records {
		if size += record.size(); size > transferMessageSize && i > 0 {
			return i
		}
	}
	return len(records)
}

// roomInMessage is the size of the largest record that fits in a message without
// a question, beside an OPT record and the signature.
func (r signedRequest) roomInMessage() int {
	const optSize = 11
	signature := responseSignature(r.signature, Success)
	return dns.MaxMsgSize - dns.MsgHeaderSize - optSize - signature.Len() - hashes[r.key.Algorithm]().Size()
}
