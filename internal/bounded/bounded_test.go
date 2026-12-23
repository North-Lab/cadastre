package bounded

import (
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

type fakeListener chan net.Conn

func (l fakeListener) Accept() (net.Conn, error) {
	if c, ok := <-l; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}

func (fakeListener) Close() error   { return nil }
func (fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

type from struct {
	net.Conn
	client net.IP
}

func (c from) RemoteAddr() net.Addr { return &net.TCPAddr{IP: c.client, Port: 1} }

// connect returns the client's end.
func (l fakeListener) connect(client net.IP) net.Conn {
	near, far := net.Pipe()
	l <- from{far, client}
	return near
}

func TestConnectionsInAllAreLimited(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clients := make(fakeListener, 2*maxConnections)
		listener := NewListener(clients, slog.New(slog.DiscardHandler))
		accepted := make(chan net.Conn, 2*maxConnections)
		go func() {
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				accepted <- c
			}
		}()
		for i := range maxConnections + 1 {
			clients.connect(net.IPv4(192, 0, 2, byte(i)))
		}
		synctest.Wait()
		if len(accepted) != maxConnections {
			t.Errorf("%d connections are open, want %d", len(accepted), maxConnections)
		}
		(<-accepted).Close()
		synctest.Wait()
		if len(accepted) != maxConnections {
			t.Errorf("after one ended, there are %d", len(accepted))
		}
		close(clients)
		(<-accepted).Close()
	})
}

func TestClosingTwiceFreesOnePlace(t *testing.T) {
	t.Parallel()
	clients := make(fakeListener, 2*maxOfOneClient)
	listener := NewListener(clients, slog.New(slog.DiscardHandler))
	// The same client can come over IPv4 or an IPv6 socket.
	client := []net.IP{net.IPv4(192, 0, 2, 1).To4(), net.IPv4(192, 0, 2, 1).To16()}
	var last net.Conn
	for i := range maxOfOneClient {
		clients.connect(client[i%2])
		var err error
		if last, err = listener.Accept(); err != nil {
			t.Fatal(err)
		}
	}
	last.Close()
	last.Close()
	clients.connect(client[0])
	refused := clients.connect(client[1])
	close(clients)
	if _, err := listener.Accept(); err != nil {
		t.Errorf("the free place gives %v", err)
	}
	if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a second one gives %v", err)
	}
	if _, err := refused.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the refused client reads %v", err)
	}
}

// One machine can use every address of an IPv6 network.
func TestConnectionsOfOneIPv6NetworkAreLimited(t *testing.T) {
	t.Parallel()
	clients := make(fakeListener, 2*maxOfOneNetwork)
	listener := NewListener(clients, slog.New(slog.DiscardHandler))
	address := func(network, host byte) net.IP { return net.IP{0x20, 1, 0xd, 0xb8, 0, 0, 0, network, 15: host} }
	for i := range maxOfOneNetwork + 10 {
		clients.connect(address(1, byte(i)))
	}
	clients.connect(address(2, 1))
	clients.connect(net.IPv4(192, 0, 2, 1))
	close(clients)
	accepted := map[string]int{}
	var last net.Conn
	for {
		c, err := listener.Accept()
		if err != nil {
			break
		}
		last = c
		accepted[c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap().String()[:3]]++
	}
	if accepted["200"] != maxOfOneNetwork+1 || accepted["192"] != 1 {
		t.Errorf("accepted %v, want %d of the full network and one of each other", accepted, maxOfOneNetwork)
	}
	last.Close()
}

func TestSoonerWriteDeadlineStays(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clients := make(fakeListener, 1)
		clients.connect(net.IPv4(192, 0, 2, 1))
		connection, err := WithWriteTimeout(clients, time.Minute).Accept()
		if err != nil {
			t.Fatal(err)
		}
		for name, set := range map[string]func(time.Time) error{"SetWriteDeadline": connection.SetWriteDeadline, "SetDeadline": connection.SetDeadline} {
			for deadline, want := range map[time.Duration]time.Duration{time.Second: time.Second, time.Hour: time.Minute, 0: time.Minute} {
				at := time.Time{}
				if deadline > 0 {
					at = time.Now().Add(deadline)
				}
				set(at)
				start := time.Now()
				if _, err := connection.Write([]byte{1}); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != want {
					t.Errorf("%s in %s: %v after %s, want %s", name, deadline, err, time.Since(start), want)
				}
			}
		}
	})
}

func TestClientThatStopsReadingLosesItsConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clients := make(fakeListener, 1)
		client := clients.connect(net.IPv4(192, 0, 2, 1))
		connection, err := WithWriteTimeout(clients, time.Minute).Accept()
		if err != nil {
			t.Fatal(err)
		}
		const chunk, slowReads = 10, 5
		go func() {
			for range slowReads {
				time.Sleep(50 * time.Second)
				io.ReadFull(client, make([]byte, chunk))
			}
		}()
		data := make([]byte, chunk)
		rand.Read(data)
		for i := range slowReads {
			if _, err := connection.Write(data); err != nil {
				t.Errorf("write %d to a slow client: %v", i, err)
			}
		}
		start := time.Now()
		if _, err := connection.Write(data); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != time.Minute {
			t.Errorf("a write to a client that stopped reading gives %v after %s", err, time.Since(start))
		}
	})
}
