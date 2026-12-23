package link

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ ahead atomic.Int64 }

func (c *clock) now() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }

func start(t *testing.T, at *clock, roster *Roster) *Link {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := New(listener, slog.New(slog.DiscardHandler), at.now)
	t.Cleanup(func() { l.Close() })
	if roster != nil {
		l.Update(*roster)
	}
	for _, accepted := range []net.Listener{l.Raft(), l.Requests()} {
		go func() {
			for {
				connection, err := accepted.Accept()
				if err != nil {
					return
				}
				go func() {
					io.Copy(connection, connection)
					connection.Close()
				}()
			}
		}()
	}
	return l
}

func newAuthority(t *testing.T) Authority {
	t.Helper()
	certificate, key, err := NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	authority, err := ReadAuthority(certificate, key)
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

func roster(authority Authority, self Identity, revision uint64, others ...Identity) *Roster {
	all := map[Identity]bool{self: true}
	for _, other := range others {
		all[other] = true
	}
	return &Roster{Authority: authority, Self: self, Nodes: all, Revision: revision}
}

func dial(t *testing.T, from, to *Link) (net.Conn, error) {
	t.Helper()
	connection, err := from.Dial(t.Context(), Raft, to.Address())
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { connection.Close() })
	return connection, echo(connection)
}

func echo(connection net.Conn) error {
	connection.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := connection.Write([]byte("x")); err != nil {
		return err
	}
	_, err := io.ReadFull(connection, make([]byte, 1))
	return err
}

var one, two, three = Identity{"one", 1}, Identity{"two", 2}, Identity{"three", 3}

func TestCertificatesRenewWithoutIntervention(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 2, two))
	b := start(t, &at, roster(authority, two, 2, one))
	for range 5 {
		if _, err := dial(t, a, b); err != nil {
			t.Fatalf("%s after the start: %v", time.Duration(at.ahead.Load()), err)
		}
		at.ahead.Add(int64(50 * 24 * time.Hour))
	}
}

func TestOnlyNodesOfTheClusterConnect(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 4, two))
	for name, test := range map[string]struct {
		roster *Roster
		works  bool
	}{
		"a node":                               {roster(authority, two, 4, one), true},
		"a node that was removed":              {roster(authority, three, 3, one, two), false},
		"a node that was removed, joined anew": {roster(authority, Identity{"two", 3}, 3, one), false},
		"a node that joined a moment ago":      {roster(authority, Identity{"four", 5}, 5, one), true},
		"a node of another cluster":            {roster(newAuthority(t), two, 4, one), false},
	} {
		if _, err := dial(t, start(t, &at, test.roster), a); (err == nil) != test.works {
			t.Errorf("%s connects with the error %v, want success: %v", name, err, test.works)
		}
	}
}

// The client here checks nothing, so only the listening node can refuse it.
func TestListeningNodeRefusesStrangers(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 2, two))
	for name, test := range map[string]struct {
		certificate tls.Certificate
		works       bool
	}{
		"a certificate of the cluster":     {issue(t, authority, two), true},
		"a certificate of another cluster": {issue(t, newAuthority(t), two), false},
		"no certificate":                   {tls.Certificate{}, false},
	} {
		for _, protocol := range []string{Raft + "/1", Requests} {
			// The handshake of the client can end before the node refuses it.
			connection, err := tls.Dial("tcp", a.Address(), &tls.Config{
				InsecureSkipVerify: true, NextProtos: []string{protocol},
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &test.certificate, nil },
			})
			if err == nil {
				err = echo(connection)
				connection.Close()
			}
			if (err == nil) != test.works || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("with %s, %s gives the error %v, want success: %v", name, protocol, err, test.works)
			}
		}
	}
}

// impostor accepts every client, shows it the certificate and sends back what it gets.
func impostor(t *testing.T, protocol string, certificate tls.Certificate) (address string) {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{certificate}, NextProtos: []string{protocol}, ClientAuth: tls.RequestClientCert,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer connection.Close()
				io.Copy(connection, connection)
			}()
		}
	}()
	return listener.Addr().String()
}

func issue(t *testing.T, by Authority, to Identity) tls.Certificate {
	t.Helper()
	certificate, err := by.issue(to, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return *certificate
}

// The listener here accepts anyone, so only the node that dials can refuse it.
func TestDialingNodeRefusesStrangers(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 4, two))
	for who, test := range map[string]struct {
		certificate tls.Certificate
		works       bool
	}{
		"a node":                    {issue(t, authority, two), true},
		"a node of another cluster": {issue(t, newAuthority(t), two), false},
		"a node that was removed":   {issue(t, authority, three), false},
	} {
		for protocol, name := range map[string]string{Raft: Raft + "/1", Requests: Requests} {
			address := impostor(t, name, test.certificate)
			connection, err := a.Dial(t.Context(), protocol, address)
			if err == nil {
				err = echo(connection)
				connection.Close()
			}
			if (err == nil) != test.works {
				t.Errorf("dialing %s for %s gives the error %v, want success: %v", who, protocol, err, test.works)
			}
		}
	}
}

func TestRemovedNodeLosesItsConnections(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 3, two, three))
	b := start(t, &at, roster(authority, two, 3, one, three))
	c := start(t, &at, roster(authority, three, 3, one, two))
	removed, err := dial(t, b, a)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := dial(t, c, a)
	if err != nil {
		t.Fatal(err)
	}
	a.Update(*roster(authority, one, 4, three))
	if err := echo(removed); err == nil {
		t.Error("the removed node is still connected")
	}
	if err := echo(kept); err != nil {
		t.Errorf("another node lost its connection: %v", err)
	}
}

func TestJoiningNodeChecksTheClusterFirst(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 1))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	connection, err := DialToJoin(ctx, a.Address(), authority.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	connection.Close()
	if connection, err := DialToJoin(ctx, a.Address(), newAuthority(t).Fingerprint()); err == nil {
		connection.Close()
		t.Error("it trusts a node of another cluster")
	}
}

// Every node shows the authority's certificate to anyone, so an impostor has it too.
func TestJoiningNodeRefusesAnImpostorWithTheRealAuthority(t *testing.T) {
	t.Parallel()
	authority := newAuthority(t)
	real, fake := issue(t, authority, one), issue(t, newAuthority(t), one)
	fake.Certificate = [][]byte{fake.Certificate[0], authority.certificate.Raw}
	for name, test := range map[string]struct {
		certificate tls.Certificate
		works       bool
	}{
		"a node of the cluster": {real, true},
		"an impostor":           {fake, false},
	} {
		address := impostor(t, Join, test.certificate)
		connection, err := DialToJoin(t.Context(), address, authority.Fingerprint())
		if err == nil {
			err = echo(connection)
			connection.Close()
		}
		if (err == nil) != test.works {
			t.Errorf("joining through %s gives the error %v, want success: %v", name, err, test.works)
		}
	}
}

func TestAuthorityWorksAfterAWrongClockIsCorrected(t *testing.T) {
	t.Parallel()
	var at clock
	at.ahead.Store(int64(-5 * 365 * 24 * time.Hour))
	authority := newAuthority(t)
	a, b := start(t, &at, roster(authority, one, 2, two)), start(t, &at, roster(authority, two, 2, one))
	if _, err := dial(t, a, b); err != nil {
		t.Error(err)
	}
}

// Each side is the versions that a node reads, from what its disk needs on.
func TestNodesTalkRaftOnlyIfEachReadsWhatTheOtherHas(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a, b := start(t, &at, roster(authority, one, 2, two)), start(t, &at, roster(authority, two, 2, one))
	for _, test := range []struct {
		a, b  [2]int
		works bool
	}{
		{[2]int{1, 1}, [2]int{1, 1}, true},
		{[2]int{1, 1}, [2]int{1, 2}, true},
		{[2]int{1, 1}, [2]int{2, 2}, false},
		{[2]int{1, 2}, [2]int{2, 3}, true},
		{[2]int{9, 11}, [2]int{10, 10}, true},
	} {
		a.UseFormats(test.a[0], test.a[1])
		b.UseFormats(test.b[0], test.b[1])
		for _, ends := range [][2]*Link{{a, b}, {b, a}} {
			if _, err := dial(t, ends[0], ends[1]); (err == nil) != test.works {
				t.Errorf("with the formats %v and %v, connecting gives %v, want success: %v", test.a, test.b, err, test.works)
			}
			if request, err := ends[0].Dial(t.Context(), Requests, ends[1].Address()); err != nil || echo(request) != nil {
				t.Errorf("with the formats %v and %v, a request gives %v", test.a, test.b, err)
			}
		}
	}
}

func TestNodeThatGetsANewerFormatLeavesThoseThatCannotReadIt(t *testing.T) {
	t.Parallel()
	var at clock
	authority := newAuthority(t)
	a := start(t, &at, roster(authority, one, 3, two, three))
	older, newer := start(t, &at, roster(authority, two, 3, one)), start(t, &at, roster(authority, three, 3, one))
	a.UseFormats(1, 2)
	newer.UseFormats(1, 2)
	open := map[string]net.Conn{}
	for name, ends := range map[string][2]*Link{
		"from the older node": {older, a}, "to the older node": {a, older},
		"from the newer node": {newer, a}, "to the newer node": {a, newer},
	} {
		connection, err := dial(t, ends[0], ends[1])
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		open[name] = connection
	}
	a.UseFormats(2, 2)
	for name, connection := range open {
		if err := echo(connection); (err == nil) != strings.Contains(name, "newer") {
			t.Errorf("after the change, the connection %s gives %v", name, err)
		}
	}
}
