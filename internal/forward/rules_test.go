package forward

import (
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

func none() []wire.Server { return nil }

func TestQuestionsOfARuleNeverGoToOtherUpstreams(t *testing.T) {
	t.Parallel()
	var elsewhere atomic.Int32
	other := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if strings.HasSuffix(q.Name(), "ts.net.") {
			elsewhere.Add(1)
		}
		return q.Reply(addressOf(q.Questions[0].Name))
	})
	silent := startUpstream(t, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
	a := answererWith(t, io.Discard, testSettings{
		defaults: func() []wire.Server { return []wire.Server{other} },
		rules:    map[wire.Name][]wire.Server{"ts.net.": {silent}},
	})
	a.attemptTimeout = 100 * time.Millisecond
	for _, name := range []string{"nas.ts.net.", "again.ts.net."} {
		if got := a.Answer(question(name)); got.Code != wire.ServerFailure {
			t.Errorf("%s answered %+v", name, got)
		}
	}
	requireAnswer(t, a, "www.example.")
	if got := elsewhere.Load(); got != 0 {
		t.Errorf("another upstream was asked %d questions of the rule", got)
	}
}

func TestNameThatNoUpstreamIsForIsRefused(t *testing.T) {
	t.Parallel()
	a := answererWith(t, io.Discard, testSettings{defaults: none, rules: map[wire.Name][]wire.Server{"ts.net.": {startWorking(t)}}})
	if !a.Enabled() {
		t.Error("with only a rule there is no upstream to ask")
	}
	requireAnswer(t, a, "nas.ts.net.")
	if got := a.Answer(question("www.example.")); got.Code != wire.Refused {
		t.Errorf("answered %+v", got)
	}
}

func TestNewOrChangedRuleAppliesToNamesInTheCacheToo(t *testing.T) {
	t.Parallel()
	missing := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Negative(dnsmessage.RCodeNameError, soaOf("net.", 3600))
	})
	settings := testSettings{
		defaults: func() []wire.Server { return []wire.Server{missing} },
		rules:    map[wire.Name][]wire.Server{},
	}
	a := answererWith(t, io.Discard, settings)
	if got := a.Answer(question("nas.ts.net.")); got.Code != wire.NameError {
		t.Fatalf("answered %+v", got)
	}
	settings.rules["ts.net."] = []wire.Server{startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Negative(dnsmessage.RCodeNameError, soaOf("ts.net.", 3600))
	})}
	if got := a.Answer(question("nas.ts.net.")); got.Code != wire.NameError || got.Authority[0].Name != "ts.net." {
		t.Errorf("with a rule, answered %+v", got)
	}
	settings.rules["ts.net."] = []wire.Server{startWorking(t)}
	requireAnswer(t, a, "nas.ts.net.")
	delete(settings.rules, "ts.net.")
	if got := a.Answer(question("nas.ts.net.")); got.Code != wire.NameError {
		t.Errorf("without the rule, answered %+v", got)
	}
}
