package forward

import (
	"fmt"
	"io"
	"net/netip"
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

func TestQuestionsOfARuleLeaveTheStateOfTheDefaultUpstreamsAlone(t *testing.T) {
	t.Parallel()
	flaky, answered := startFlaky(t)
	working := startWorking(t)
	encrypted := startWorking(t)
	encrypted.Protocol, encrypted.TLSName = wire.DoT, "dns.example"
	var log harness.LogBuffer
	a := answererWith(t, &log, testSettings{
		defaults: func() []wire.Server { return []wire.Server{encrypted, flaky, working} },
		rules:    map[wire.Name][]wire.Server{"ts.net.": {startWorking(t)}},
	})
	a.attemptTimeout, a.upstreams.checkTimeout = 300*time.Millisecond, 300*time.Millisecond
	requireAnswer(t, a, "lost.example.")
	for i := range 2 {
		requireAnswer(t, a, fmt.Sprintf("nas%d.ts.net.", i))
		requireAnswer(t, a, fmt.Sprintf("www%d.example.", i))
	}
	if got := answered.Load(); got != 0 {
		t.Errorf("the default upstream out of use was asked %d questions", got)
	}
	if strings.Contains(log.String(), "no encrypted default upstream is left") {
		t.Errorf("a question of the rule counts as one to the default upstreams: %s", log.String())
	}
}

func TestCacheHasAPartitionForEachRuleAndItsUpstreams(t *testing.T) {
	t.Parallel()
	server := wire.NamedServer{Name: "a", Server: wire.Server{Address: netip.MustParseAddrPort("192.0.2.1:853"), Protocol: wire.DoT, TLSName: "a.example"}}
	other, renamed := server, server
	other.TLSName, renamed.Name = "b.example", "b"
	seen := map[string]bool{}
	for _, r := range []route{
		{"ts.net.", []wire.NamedServer{server}}, {"ts.net.", []wire.NamedServer{other}}, {"ts.net.", []wire.NamedServer{server, other}},
		{"lab.ts.net.", []wire.NamedServer{server}}, {"", []wire.NamedServer{server}},
	} {
		if seen[r.partition()] {
			t.Errorf("%+v shares the partition %q", r, r.partition())
		}
		seen[r.partition()] = true
	}
	if (route{"", []wire.NamedServer{server}}).partition() != (route{"", []wire.NamedServer{other}}).partition() {
		t.Error("other default upstreams get another partition")
	}
	if (route{"ts.net.", []wire.NamedServer{server}}).partition() != (route{"ts.net.", []wire.NamedServer{renamed}}).partition() {
		t.Error("another name for the same upstream gives another partition")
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
