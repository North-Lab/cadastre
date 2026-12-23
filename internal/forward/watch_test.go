package forward

import (
	"io"
	"log/slog"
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
	} {
		server := startUpstream(t, answer)
		stream := events.NewStream()
		asked := make(chan Asked, 10)
		stream.Consume("test", func(events.Event) bool { return true }, func(e events.Event) { asked <- e.(Asked) })
		settings := testSettings{defaults: func() []wire.Server { return []wire.Server{server} }}
		a := New(t.Context(), settings, stream, slog.New(slog.NewTextHandler(io.Discard, nil)))
		a.attemptTimeout = 200 * time.Millisecond
		a.Answer(question("www.example."))
		if got := <-asked; got.Server != server || got.Outcome != want || got.Took <= 0 {
			t.Errorf("the event is %+v, want the outcome %s", got, want)
		}
	}
}
