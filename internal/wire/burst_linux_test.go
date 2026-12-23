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

func TestALargerReceiveBufferOfTheSystemIsKept(t *testing.T) {
	t.Parallel()
	udp, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	// This stands for a larger net.core.rmem_default.
	if err := udp.SetReadBuffer(2 * udpReceiveBuffer); err != nil {
		t.Fatal(err)
	}
	before, err := receiveBuffer(udp)
	if err != nil {
		t.Fatal(err)
	}
	if before <= 2*udpReceiveBuffer {
		t.Skipf("net.core.rmem_max allows only %d bytes", before)
	}
	if err := growReceiveBuffer(udp); err != nil {
		t.Fatal(err)
	}
	if after, err := receiveBuffer(udp); err != nil || after != before {
		t.Errorf("the buffer had %d bytes, and now has %d: %v", before, after, err)
	}
}
