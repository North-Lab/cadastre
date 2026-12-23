package wire

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestQueriesThatArriveDuringAPauseAreAllAnswered(t *testing.T) {
	t.Parallel()
	// More than fit in the buffer that a socket has if nobody asks for a larger one.
	const queries = 400
	listener, err := Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("udp", listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.(*net.UDPConn).SetReadBuffer(udpReceiveBuffer); err != nil {
		t.Fatal(err)
	}
	for range queries {
		if _, err := client.Write(message(1, 0, raw("www", "example"), []byte{0, 1, 0, 1})); err != nil {
			t.Fatal(err)
		}
	}

	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- listener.Serve(ctx, Handlers{Query: func(Query) Response { return Response{} }}, slog.New(slog.DiscardHandler))
	}()
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buffer := make([]byte, 512)
	for answered := range queries {
		if _, err := client.Read(buffer); err != nil {
			t.Fatalf("only %d of %d queries were answered: %v", answered, queries, err)
		}
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
}
