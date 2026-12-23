package replay

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/special"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestCancelledReplayStopsWaitingForItsTurns(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := replayer{timeout: time.Second, turns: make(chan time.Time)}
	if d := r.compare(ctx, Question{"www.example.", wire.TypeA}); !errors.Is(d.old.err, context.Canceled) || !errors.Is(d.new.err, context.Canceled) {
		t.Errorf("%+v", d)
	}
	nowhere := netip.MustParseAddrPort("127.0.0.1:1")
	if report, err := Run(ctx, Servers{Old: nowhere, New: nowhere, Rate: 1, Timeout: time.Second}, nil); report != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%+v, %v", report, err)
	}
}

func TestReplayCancelledHalfwayGivesNoReport(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := netip.MustParseAddrPort(harness.StartUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() {
			return q.Reply()
		}
		cancel()
		return nil
	}))
	questions := []Question{{"a.example.", wire.TypeA}, {"b.example.", wire.TypeA}}
	report, err := Run(ctx, Servers{Old: server, New: server, Rate: 1000, Timeout: time.Minute}, questions)
	if report != nil || err != context.Canceled {
		t.Errorf("%+v, %v", report, err)
	}
}

func TestSpecialQuestionsAreAboutNamesThatCadastreAnswersItself(t *testing.T) {
	t.Parallel()
	for _, q := range specialQuestions {
		if _, ok := special.Answer(wire.Query{Name: q.Name, Type: q.Type}); !ok {
			t.Errorf("%s is not about a special name", q)
		}
	}
}
