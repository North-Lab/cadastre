package link

import (
	"context"
	"io"
	"log/slog"
	"net"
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
	l := newLink(listener, slog.New(slog.DiscardHandler), at.now)
	t.Cleanup(func() { l.Close() })
	if roster != nil {
		l.Update(*roster)
	}
	go func() {
		for {
			connection, err := l.Raft().Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(connection, connection)
				connection.Close()
			}()
		}
	}()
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
