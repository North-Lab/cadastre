package test

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// connectionsOfOneClient is what docs/operating.md says that one address can have.
const connectionsOfOneClient = 64

// dialFrom connects from another address of this machine, which makes it another client.
func dialFrom(t *testing.T, source, address string) net.Conn {
	t.Helper()
	connection, err := (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}).Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	connection.SetDeadline(time.Now().Add(30 * time.Second))
	return connection
}

func TestOneClientHasALimitedNumberOfConnections(t *testing.T) {
	t.Parallel()
	const greedy, other, more = "127.0.0.2", "127.0.0.3", 20
	node := harness.Start(t, harness.NewConfig(t))
	query := question{name: "home.example.", recordType: dnsmessage.TypeA}.pack(t)
	for name, test := range map[string]struct {
		address string
		works   func(net.Conn) bool
	}{
		"DNS": {node.DNSAddresses[0], func(connection net.Conn) bool {
			if _, err := connection.Write(framed(query)); err != nil {
				return false
			}
			_, err := readFrame(connection)
			return err == nil
		}},
		"the API": {node.Address, func(connection net.Conn) bool {
			return tls.Client(connection, &tls.Config{InsecureSkipVerify: true}).Handshake() == nil
		}},
		"the metrics": {node.MetricsAddresses[0], func(connection net.Conn) bool {
			if _, err := connection.Write([]byte("GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
				return false
			}
			response, err := http.ReadResponse(bufio.NewReader(connection), nil)
			return err == nil && response.StatusCode == http.StatusOK
		}},
	} {
		var open []net.Conn
		for range connectionsOfOneClient + more {
			open = append(open, dialFrom(t, greedy, test.address))
		}
		working := 0
		for _, connection := range open {
			if test.works(connection) {
				working++
			}
		}
		if working != connectionsOfOneClient {
			t.Errorf("%s: %d connections of one client work, want %d", name, working, connectionsOfOneClient)
		}
		if !test.works(dialFrom(t, other, test.address)) {
			t.Errorf("%s: another client cannot connect", name)
		}
		for _, connection := range open {
			connection.Close()
		}
		// The node may notice only after a moment that they are closed.
		for start := time.Now(); !test.works(dialFrom(t, greedy, test.address)); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > 30*time.Second {
				t.Fatalf("%s: the client cannot connect again", name)
			}
		}
	}
	node.RequireLogged("a client has too many connections")
}

// Every answer here is the largest that there is, and none is read.
func TestMemoryIsBoundedWhenClientsDoNotReadTheirAnswers(t *testing.T) {
	t.Parallel()
	const clients, queries = 4 * connectionsOfOneClient, 200
	// It takes about 300 MiB, and 800 if every waiting reply is packed.
	const limit = 500 << 20
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("big.home.example", "TXT", 60, largeValues()...))
	packet := question{name: "big.home.example.", recordType: dnsmessage.TypeTXT}.pack(t)
	var all []byte
	for range queries {
		all = append(binary.BigEndian.AppendUint16(all, uint16(len(packet))), packet...)
	}
	var open []net.Conn
	for i := range clients {
		connection := dialFrom(t, net.IPv4(127, 0, 1, byte(i/connectionsOfOneClient)).String(), node.DNSAddresses[0])
		connection.(*net.TCPConn).SetReadBuffer(4 << 10)
		if _, err := connection.Write(all); err != nil {
			t.Fatal(err)
		}
		open = append(open, connection)
	}
	// The node gives up on them after a few seconds, and meanwhile answers others.
	got := ask(t, node, "tcp", question{name: "home.example.", recordType: dnsmessage.TypeSOA})
	if got.RCode != dnsmessage.RCodeSuccess {
		t.Errorf("another client is answered %s", got.RCode)
	}
	// Until then the memory can still grow. Reading would let the node go on.
	for i, connection := range open {
		connection.SetDeadline(time.Now().Add(30 * time.Second))
		for {
			if _, err := connection.Write([]byte{0}); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("connection %d is still open", i)
			} else if err != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if peak := peakMemory(t, node); peak > limit {
		t.Errorf("the node used %d MiB", peak>>20)
	} else {
		t.Logf("the node used %d MiB", peak>>20)
	}
}

// Together they take every place that the API has, so others wait until the node closes them.
func TestAPIClosesConnectionsThatNeverFinishTheirRequests(t *testing.T) {
	t.Parallel()
	const connectionsInAll, wait = 512, 45 * time.Second
	node := harness.Start(t, harness.NewConfig(t))
	var open []net.Conn
	for i := range connectionsInAll {
		connection := dialFrom(t, net.IPv4(127, 0, 2, byte(1+i/connectionsOfOneClient)).String(), node.Address)
		open = append(open, connection)
		if i%2 == 0 {
			continue
		}
		secured := tls.Client(connection, &tls.Config{InsecureSkipVerify: true})
		if _, err := secured.Write([]byte("GET /v1/health HTTP/1.1\r\nHost: x\r\nX-Slow: ")); err != nil {
			t.Fatal(err)
		}
	}
	for i, connection := range open {
		connection.SetDeadline(time.Now().Add(wait))
		if _, err := io.Copy(io.Discard, connection); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("connection %d is still open", i)
		}
	}
	requireStatus(t, "health", http.StatusOK, "")(node.Client().GetHealthWithResponse(t.Context()))
}

// The node stops reading requests once its answers have nowhere to go, so in the end
// the client cannot write either.
func TestAPIClosesTheConnectionOfAClientThatDoesNotRead(t *testing.T) {
	t.Parallel()
	const wait = 75 * time.Second
	node := harness.Start(t, harness.NewConfig(t))
	connection := dialFrom(t, "127.0.0.2", node.Address)
	secured := tls.Client(connection, &tls.Config{InsecureSkipVerify: true})
	if err := secured.Handshake(); err != nil {
		t.Fatal(err)
	}
	connection.SetDeadline(time.Now().Add(wait))
	requests := bytes.Repeat([]byte("GET /v1/health HTTP/1.1\r\nHost: x\r\n\r\n"), 100)
	for {
		if _, err := secured.Write(requests); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the connection is still open after %s", wait)
		} else if err != nil {
			return
		}
	}
}
