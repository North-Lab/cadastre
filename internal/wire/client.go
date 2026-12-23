package wire

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"codeberg.org/miekg/dns"
)

// truncatedFlag is the TC flag in the third byte of a message.
const truncatedFlag = 0x02

var errOtherQuestion = errors.New("the answer is to another question")

type plainClient struct{ server netip.AddrPort }

// Exchange asks over UDP, and then over TCP if the answer did not fit.
func (c plainClient) Exchange(ctx context.Context, q Query) (Response, error) {
	query, err := newQuery(q)
	if err != nil {
		return Response{}, err
	}
	answer, err := exchange(ctx, "udp", c.server, query, readDatagram)
	if err == nil && answer.Truncated {
		if answer, err = exchange(ctx, "tcp", c.server, query, readStream); err == nil && answer.Truncated {
			err = errTruncated
		}
	}
	if err != nil {
		return Response{}, err
	}
	return received(answer), nil
}

// newQuery asks for the AD flag, which costs nothing and tells whether the
// server validated the answer (RFC 6840, section 5.7).
func newQuery(q Query) (*dns.Msg, error) {
	question := &dns.RFC3597{Hdr: dns.Header{Name: string(q.Name), Class: dns.ClassINET}}
	question.RRType = uint16(q.Type)
	m := &dns.Msg{Question: []dns.RR{question}}
	m.ID = dns.ID()
	m.RecursionDesired = true
	m.AuthenticatedData = true
	m.CheckingDisabled = q.CheckingDisabled
	m.Security = q.DNSSEC
	m.UDPSize = udpQuerySize
	return m, m.Pack()
}

type reader func(net.Conn, *dns.Msg) (*dns.Msg, error)

func exchange(ctx context.Context, network string, server netip.AddrPort, query *dns.Msg, read reader) (*dns.Msg, error) {
	connection, err := (&net.Dialer{}).DialContext(ctx, network, server.String())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	defer context.AfterFunc(ctx, func() { connection.SetDeadline(time.Unix(1, 0)) })()
	packet := query.Data
	if network == "udp" {
		packet = packet[dns.MsgPrefixSize:]
	} else {
		binary.BigEndian.PutUint16(packet, uint16(len(packet)-dns.MsgPrefixSize))
	}
	if _, err := connection.Write(packet); err != nil {
		return nil, err
	}
	return read(connection, query)
}

// readDatagram waits for the answer and ignores any other packet, because
// anyone can send one.
func readDatagram(connection net.Conn, query *dns.Msg) (*dns.Msg, error) {
	buffer := make([]byte, dns.MsgPrefixSize+4096)
	for {
		n, err := connection.Read(buffer[dns.MsgPrefixSize:])
		if err != nil {
			return nil, err
		}
		if n == len(buffer)-dns.MsgPrefixSize {
			// The rest was lost, because the server ignores the size it was told.
			buffer[dns.MsgPrefixSize+2] |= truncatedFlag
		}
		answer, err := decodeAnswer(buffer[:dns.MsgPrefixSize+n], query)
		if !errors.Is(err, errOtherQuestion) {
			return answer, err
		}
	}
}

func readStream(connection net.Conn, query *dns.Msg) (*dns.Msg, error) {
	answer := &dns.Msg{Data: make([]byte, dns.MsgPrefixSize)}
	if _, err := answer.ReadFrom(connection); err != nil {
		return nil, err
	}
	return decodeAnswer(answer.Data, query)
}

// decodeAnswer leaves out the records of a truncated answer, because the last
// one may be cut off.
func decodeAnswer(data []byte, query *dns.Msg) (*dns.Msg, error) {
	m := &dns.Msg{Data: data}
	m.Options = dns.MsgOptionUnpackQuestion
	if err := m.Unpack(); err != nil || !m.Response || m.ID != query.ID || m.Opcode != dns.OpcodeQuery {
		return nil, errOtherQuestion
	}
	if refused := len(m.Question) == 0 && m.Rcode != dns.RcodeSuccess; !refused && !sameQuestion(m.Question, query.Question[0]) {
		return nil, errOtherQuestion
	}
	if m.Truncated {
		return m, nil
	}
	if err := checkNames(data[dns.MsgPrefixSize:]); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnusable, err)
	}
	m.Options = dns.MsgOptionUnpack
	if err := m.Unpack(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnusable, err)
	}
	return m, nil
}

// DecodeAnswerForTest reads a message as the answer to a question, as every Client
// does with what its server sends, but takes any ID. That check is a defence against
// forged answers, so only tests may use this.
func DecodeAnswerForTest(q Query, message []byte) (Response, error) {
	query, err := newQuery(q)
	if err != nil {
		return Response{}, err
	}
	if len(message) >= 2 {
		query.ID = binary.BigEndian.Uint16(message)
	}
	answer, err := decodeAnswer(append(make([]byte, dns.MsgPrefixSize), message...), query)
	if err != nil {
		return Response{}, err
	}
	if answer.Truncated {
		return Response{}, errTruncated
	}
	return received(answer), nil
}

func sameQuestion(got []dns.RR, asked dns.RR) bool {
	return len(got) == 1 && questionType(got[0]) == questionType(asked) && got[0].Header().Class == asked.Header().Class &&
		Name(got[0].Header().Name).Key() == Name(asked.Header().Name).Key()
}

func received(m *dns.Msg) Response {
	return Response{
		Code:              Code(m.Rcode),
		Authoritative:     m.Authoritative,
		AuthenticatedData: m.AuthenticatedData,
		Blocked:           slices.ContainsFunc(m.Pseudo, saysBlocked),
		Answer:            fromRRs(m.Answer),
		Authority:         fromRRs(m.Ns),
		Additional:        fromRRs(m.Extra),
	}
}

func saysBlocked(option dns.RR) bool {
	extended, ok := option.(*dns.EDE)
	return ok && slices.Contains([]uint16{dns.ExtendedErrorBlocked, dns.ExtendedErrorCensored, dns.ExtendedErrorFiltered}, extended.InfoCode)
}

func fromRRs(rrs []dns.RR) []Record {
	records := make([]Record, 0, len(rrs))
	for _, rr := range rrs {
		header := rr.Header()
		if header.Class != dns.ClassINET {
			continue
		}
		records = append(records, Record{Name(header.Name), usableTTL(header.TTL), dataOf(rr)})
	}
	return records
}
