package forward

import (
	"io"
	"log/slog"
	"maps"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestEachQuestionToAnUpstreamIsAnEventWithItsOutcome(t *testing.T) {
	t.Parallel()
	for want, answer := range map[Outcome]func(harness.UpstreamQuery) *dnsmessage.Message{
		GotAnswer:    func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressOf(q.Questions[0].Name)) },
		GotErrorCode: func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Negative(dnsmessage.RCodeServerFailure) },
		GotUnusable: func(q harness.UpstreamQuery) *dnsmessage.Message {
			return q.Negative(dnsmessage.RCodeSuccess, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example."), Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName("ns.example.")},
			})
		},
		TimedOut: silent,
		Failed:   nil,
	} {
		server := closedServer(t)
		if answer != nil {
			server = startUpstream(t, answer)
		}
		stream := events.NewStream()
		asked := make(chan Asked, 10)
		stream.Consume("test", func(events.Event) bool { return true }, func(e events.Event) { asked <- e.(Asked) })
		settings := testSettings{defaults: func() []wire.Server { return []wire.Server{server} }}
		a := New(t.Context(), settings, stream, slog.New(slog.NewTextHandler(io.Discard, nil)))
		a.attemptTimeout = 200 * time.Millisecond
		a.Answer(question("www.example."))
		if got := <-asked; got.Upstream != "default-0" || got.Server != server || got.Outcome != want || got.Took <= 0 {
			t.Errorf("the event is %+v, want the outcome %s", got, want)
		}
	}
}

// closedServer refuses connections.
func closedServer(t *testing.T) wire.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return wire.Server{Address: listener.Addr().(*net.TCPAddr).AddrPort(), Protocol: wire.DoT, TLSName: "dns.example"}
}

func TestUpstreamsWithOneServerShareItsStateAndAreTheirOwnInEvents(t *testing.T) {
	t.Parallel()
	server := startUpstream(t, silent)
	stream := events.NewStream()
	asked := make(chan Asked, 10)
	stream.Consume("test", func(events.Event) bool { return true }, func(e events.Event) { asked <- e.(Asked) })
	settings := testSettings{
		defaults: func() []wire.Server { return []wire.Server{server} },
		rules:    map[wire.Name][]wire.Server{"ts.net.": {server}},
	}
	a := New(t.Context(), settings, stream, slog.New(slog.DiscardHandler))
	a.attemptTimeout = 100 * time.Millisecond
	for name, want := range map[wire.Name]string{"www.example.": "default-0", "nas.ts.net.": "rule-0"} {
		a.Answer(question(string(name)))
		for range rounds {
			if got := <-asked; got.Upstream != want || got.Server != server {
				t.Errorf("a question about %s is the event %+v, want the upstream %s", name, got, want)
			}
		}
	}
	if got := a.InUse(); !maps.Equal(got, map[string]bool{"default-0": false, "rule-0": false}) {
		t.Errorf("in use: %v", got)
	}
}
