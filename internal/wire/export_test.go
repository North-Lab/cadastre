package wire

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"codeberg.org/miekg/dns"
)

// These are for tests in wire_test, which can use the packages that import this one.

// SignForTest adds a TSIG record to a message without the help of the library.
func SignForTest(packet []byte, keyName string, key Key) []byte {
	const fudge = 300
	name := func(n string) []byte { return raw(strings.Split(strings.TrimSuffix(n, "."), ".")...) }
	at := uint64(time.Now().Unix())
	var signedAt []byte
	signedAt = binary.BigEndian.AppendUint16(signedAt, uint16(at>>32))
	signedAt = binary.BigEndian.AppendUint32(signedAt, uint32(at))
	signedAt = binary.BigEndian.AppendUint16(signedAt, fudge)
	algorithm := name(string(key.Algorithm))

	mac := hmac.New(hashes[key.Algorithm], key.Secret)
	mac.Write(packet)
	mac.Write(name(strings.ToLower(keyName)))
	mac.Write([]byte{0, dns.ClassANY, 0, 0, 0, 0})
	mac.Write(algorithm)
	mac.Write(signedAt)
	mac.Write([]byte{0, 0, 0, 0})
	sum := mac.Sum(nil)

	data := append(bytes.Clone(algorithm), signedAt...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(sum)))
	data = append(append(data, sum...), packet[0], packet[1], 0, 0, 0, 0)
	signed := append(bytes.Clone(packet), name(keyName)...)
	signed = append(signed, 0, byte(dns.TypeTSIG), 0, dns.ClassANY, 0, 0, 0, 0)
	signed = binary.BigEndian.AppendUint16(signed, uint16(len(data)))
	signed = append(signed, data...)
	binary.BigEndian.PutUint16(signed[10:], binary.BigEndian.Uint16(signed[10:])+1)
	return signed
}

// recorder is a connection on which a client only reads.
type recorder struct {
	net.Conn
	written bytes.Buffer
}

func (r *recorder) Write(p []byte) (int, error) { return r.written.Write(p) }

func (r *recorder) SetWriteDeadline(time.Time) error { return nil }

func (r *recorder) Close() error { return nil }

func (r *recorder) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

type recordingWriter struct {
	dns.ResponseWriter
	conn *halfCloseConn
}

func (w recordingWriter) Conn() net.Conn { return w.conn }

func (w recordingWriter) RemoteAddr() net.Addr { return w.conn.RemoteAddr() }

func (w recordingWriter) Write(p []byte) (int, error) { return w.conn.Write(p) }

func (w recordingWriter) Close() error { return w.conn.Close() }

// Respond returns the replies to one message over TCP, from the same steps as the
// server's, which is all in one goroutine. The error is about something that no
// message may cause, such as a panic. A message that the server does not accept
// has no replies.
func Respond(handlers Handlers, packet []byte) ([][]byte, error) {
	var log bytes.Buffer
	s := &server{handlers.Query, handlers.Updates, handlers.Transfers, slog.New(slog.NewTextHandler(&log, nil))}
	m := &dns.Msg{Data: append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)}
	m.Options = dns.MsgOptionUnpackQuestion
	if m.Unpack() != nil || s.accept(m) != dns.MsgAccept {
		return nil, nil
	}
	m.Options = dns.MsgOptionUnpack
	var sent recorder
	s.ServeDNS(context.Background(), recordingWriter{conn: &halfCloseConn{Conn: &sent, replied: make(chan struct{}, 1)}}, m)
	if log.Len() > 0 {
		return nil, fmt.Errorf("the server logged %s", log.String())
	}
	var replies [][]byte
	for stream := sent.written.Bytes(); len(stream) > 0; {
		size := 2 + int(binary.BigEndian.Uint16(stream))
		replies = append(replies, stream[2:size])
		stream = stream[size:]
	}
	if len(replies) == 0 {
		return nil, fmt.Errorf("the message has no reply")
	}
	return replies, nil
}

// Reply is what a client reads from the replies to one message.
type Reply struct {
	Code Code
	// IsSigned is whether every message has a signature, which was good.
	IsSigned bool
	Answer   []Record
}

// ReadReplies decodes the replies to a signed request, and checks what it can
// without knowing the question.
func ReadReplies(request []byte, replies [][]byte, key Key) (Reply, error) {
	result := Reply{IsSigned: true}
	asked := &dns.Msg{Data: append(make([]byte, 2), request...)}
	if err := asked.Unpack(); err != nil {
		return Reply{}, err
	}
	options := dns.TSIGOption{RequestMAC: signatureOf(asked).MAC}
	for i, reply := range replies {
		m := &dns.Msg{Data: append(make([]byte, 2), reply...)}
		if err := m.Unpack(); err != nil {
			return Reply{}, fmt.Errorf("reply %d: %w", i, err)
		}
		if m.ID != asked.ID || !m.Response || m.Opcode != asked.Opcode {
			return Reply{}, fmt.Errorf("reply %d has the header %+v", i, m.MsgHeader)
		}
		if t := signatureOf(m); t == nil || t.MACSize == 0 {
			result.IsSigned = false
		} else if err := dns.TSIGVerify(m, signer{key}, &options); err != nil {
			return Reply{}, fmt.Errorf("reply %d, with the MAC %s: %w", i, hex.EncodeToString([]byte(t.MAC)), err)
		}
		options.TimersOnly = true
		result.Code = Code(m.Rcode)
		result.Answer = append(result.Answer, fromRRs(m.Answer)...)
	}
	return result, nil
}
