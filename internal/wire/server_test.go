package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"codeberg.org/miekg/dns"
)

func TestServerThatFailsBeforeItStartsIsReported(t *testing.T) {
	t.Parallel()
	server := dns.NewServer()
	server.Net = "no such network"
	if err := start(t.Context(), "UDP", server, make(chan error, 1)); err == nil || !strings.Contains(err.Error(), "bad network") {
		t.Errorf("got %v, want the library's error", err)
	}
}

func TestResponseThatCannotBePackedIsLoggedAndAnswersSERVFAIL(t *testing.T) {
	t.Parallel()
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	text, err := ParseData(TypeTXT, `"`+strings.Repeat("x", 255)+`"`)
	if err != nil {
		t.Fatal(err)
	}
	tooLarge := make([]Record, 300)
	for i := range tooLarge {
		tooLarge[i] = Record{Name: "big.example.", Data: text}
	}
	var logged bytes.Buffer
	ctx, stop := context.WithCancel(t.Context())
	served, answered := make(chan error, 1), make(chan Answered, 1)
	go func() {
		served <- listener.Serve(ctx, Handlers{
			Query:    func(Query) Response { return Response{Answer: tooLarge, Reason: "local"} },
			Answered: func(a Answered) { answered <- a },
		}, slog.New(slog.NewTextHandler(&logged, nil)))
	}()

	connection, err := net.Dial("tcp", listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	packet := message(1, 0, raw("big", "example"), []byte{0, 16, 0, 1})
	if _, err := connection.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)); err != nil {
		t.Fatal(err)
	}
	var response [14]byte
	if _, err := io.ReadFull(connection, response[:]); err != nil {
		t.Fatal(err)
	}
	if code := response[5] & 0xF; code != dns.RcodeServerFailure {
		t.Errorf("code %d, want SERVFAIL", code)
	}
	if got := <-answered; got.Code != ServerFailure || got.Reason != Unpackable || got.Name != "big.example." {
		t.Errorf("the query is reported as %+v, want SERVFAIL and %s", got, Unpackable)
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
	if !strings.Contains(logged.String(), "name=big.example. type=TXT") {
		t.Errorf("the log does not name the question: %q", logged.String())
	}
}
