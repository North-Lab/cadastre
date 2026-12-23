package forward

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

func startUpstream(t *testing.T, answer func(harness.UpstreamQuery) *dnsmessage.Message) wire.Server {
	t.Helper()
	return wire.Server{Address: netip.MustParseAddrPort(harness.StartUpstream(t, answer)), Protocol: wire.Plain}
}

// testSettings has the default servers and those of each rule, by its domain.
type testSettings struct {
	defaults func() []wire.Server
	rules    map[wire.Name][]wire.Server
	maxStale time.Duration
}

func (s testSettings) Route(name wire.Name) (wire.Name, []wire.NamedServer) {
	for domain, servers := range s.rules {
		if _, ok := name.LabelsBelow(domain); ok {
			return domain, named("rule", servers)
		}
	}
	return "", named("default", s.defaults())
}

func (s testSettings) HasRuleIn(wire.Name) bool { return false }

func (s testSettings) Servers() []wire.NamedServer {
	all := named("default", s.defaults())
	for _, servers := range s.rules {
		all = append(all, named("rule", servers)...)
	}
	return all
}

// named calls the servers prefix-0, prefix-1 and so on.
func named(prefix string, servers []wire.Server) []wire.NamedServer {
	var all []wire.NamedServer
	for i, server := range servers {
		all = append(all, wire.NamedServer{Name: fmt.Sprintf("%s-%d", prefix, i), Server: server})
	}
	return all
}

func (s testSettings) MaxStaleAge() time.Duration { return s.maxStale }

func answererOf(t *testing.T, log io.Writer, servers ...wire.Server) *Answerer {
	t.Helper()
	return answererWith(t, log, testSettings{defaults: func() []wire.Server { return servers }})
}

func answererWith(t *testing.T, log io.Writer, settings testSettings) *Answerer {
	t.Helper()
	return New(t.Context(), settings, events.NewStream(), slog.New(slog.NewTextHandler(log, nil)))
}

// startFlaky starts an upstream that ignores checks and names that start with
// "lost", and counts the other questions. Asking it for such a name takes it
// out of use for the rest of the test.
func startFlaky(t *testing.T) (wire.Server, *atomic.Int32) {
	t.Helper()
	var answered atomic.Int32
	return startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() || strings.HasPrefix(q.Name(), "lost") {
			return nil
		}
		answered.Add(1)
		return q.Reply(addressOf(q.Questions[0].Name))
	}), &answered
}

func startWorking(t *testing.T) wire.Server {
	t.Helper()
	return startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Reply(addressOf(q.Questions[0].Name))
	})
}

func requireAnswer(t *testing.T, a *Answerer, name string) {
	t.Helper()
	if got := a.Answer(question(name)); len(got.Answer) != 1 {
		t.Fatalf("%s answered %+v", name, got)
	}
}

func question(name string) wire.Query {
	return wire.Query{Name: wire.Name(name), Type: wire.TypeA, RecursionDesired: true}
}

func addressOf(name dnsmessage.Name) dnsmessage.Resource {
	return dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 3600},
		Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
	}
}

func TestQuestionsBeyondTheLimitFailAtOnce(t *testing.T) {
	t.Parallel()
	const limit = 2
	arrived, release := make(chan struct{}, limit), make(chan struct{})
	server := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if strings.HasPrefix(q.Name(), "slow") {
			arrived <- struct{}{}
			<-release
		}
		return q.Reply(addressOf(q.Questions[0].Name))
	})
	a := answererOf(t, io.Discard, server)
	a.waiting = make(chan struct{}, limit)
	if got := a.Answer(question("cached.example.")); len(got.Answer) != 1 {
		t.Fatalf("answered %+v", got)
	}

	answers := make(chan wire.Response, limit)
	for i := range limit {
		go func() { answers <- a.Answer(question(fmt.Sprintf("slow%d.example.", i))) }()
	}
	for range limit {
		<-arrived
	}
	start := time.Now()
	if got := a.Answer(question("more.example.")); got.Code != wire.ServerFailure || got.Reason != Overloaded {
		t.Errorf("a question beyond the limit answers %+v", got)
	}
	if got := a.Answer(question("cached.example.")); len(got.Answer) != 1 || got.Reason != FromCache {
		t.Errorf("a cached name answers %+v", got)
	}
	if passed := time.Since(start); passed > attemptTimeout/2 {
		t.Errorf("the answers took %s", passed)
	}
	close(release)
	for range limit {
		if got := <-answers; len(got.Answer) != 1 {
			t.Errorf("a question that waited answers %+v", got)
		}
	}
	for i := range 2 * limit {
		if got := a.Answer(question(fmt.Sprintf("later%d.example.", i))); len(got.Answer) != 1 {
			t.Errorf("a later question answers %+v", got)
		}
	}
}

func TestSimultaneousIdenticalQuestionsCauseOneUpstreamQuery(t *testing.T) {
	t.Parallel()
	const clients = 50
	release := make(chan struct{})
	var queries atomic.Int32
	a := answererOf(t, io.Discard, startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		queries.Add(1)
		<-release
		return q.Reply(addressOf(q.Questions[0].Name))
	}))
	// Asking a silent upstream again would look like a question that was not shared.
	a.answerTimeout, a.attemptTimeout = time.Hour, time.Hour

	var asking sync.WaitGroup
	for range clients {
		asking.Go(func() {
			if got := a.Answer(question("slow.example.")); len(got.Answer) != 1 {
				t.Errorf("answered %+v", got)
			}
		})
	}
	for start := time.Now(); len(a.waiting) < clients; time.Sleep(time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			t.Errorf("only %d of %d questions are waiting", len(a.waiting), clients)
			break
		}
	}
	close(release)
	asking.Wait()
	if got := queries.Load(); got != 1 {
		t.Errorf("%d clients caused %d queries", clients, got)
	}
}

type panicking struct{ testSettings }

func (panicking) Servers() []wire.NamedServer { panic("a bug") }

func TestPanicWhileAskingTheUpstreamsFailsOnlyThatQuestion(t *testing.T) {
	t.Parallel()
	server := startWorking(t)
	var log harness.LogBuffer
	a := New(t.Context(), panicking{testSettings{defaults: func() []wire.Server { return []wire.Server{server} }}}, events.NewStream(), slog.New(slog.NewTextHandler(&log, nil)))
	if got := a.Answer(question("www.example.")); got.Code != wire.ServerFailure {
		t.Errorf("answered %+v", got)
	}
	log.Require(t, "asking the upstreams failed")
	log.Require(t, "a bug")
	if len(a.waiting) != 0 {
		t.Errorf("%d questions still count as waiting", len(a.waiting))
	}
}

func TestOneProblemDoesNotHideAnotherInTheLog(t *testing.T) {
	t.Parallel()
	server := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Negative(dnsmessage.RCodeServerFailure)
	})
	var log bytes.Buffer
	a := answererOf(t, &log, server)
	for round := range 2 {
		slots := a.waiting
		a.waiting = make(chan struct{})
		a.Answer(question(fmt.Sprintf("full%d.example.", round)))
		a.waiting = slots
		a.Answer(question(fmt.Sprintf("failing%d.example.", round)))
	}
	for _, message := range []string{"too many questions", "no upstream answered"} {
		if logged := strings.Count(log.String(), message); logged != 1 {
			t.Errorf("%q was logged %d times, want once: %s", message, logged, log.String())
		}
	}
	if !strings.Contains(log.String(), server.String()) {
		t.Errorf("the log does not say which upstream failed: %s", log.String())
	}
}

// paddedUpstream sends as many unrelated records as fit with each answer: with
// an address for names that start with a, and with an SOA for all others.
func paddedUpstream(t *testing.T) wire.Server {
	t.Helper()
	padding := make([]dnsmessage.Resource, 4000)
	for i := range padding {
		padding[i] = addressOf(dnsmessage.MustNewName("unrelated.example."))
	}
	soa := dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example."), Class: dnsmessage.ClassINET, TTL: 3600},
		Body:   &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns.example."), MBox: dnsmessage.MustNewName("joe.example."), MinTTL: 3600},
	}
	return startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.Network == "udp" {
			m := q.Reply()
			m.Truncated = true
			return m
		}
		if q.Name()[0] == 'a' {
			return q.Reply(append([]dnsmessage.Resource{addressOf(q.Questions[0].Name)}, padding...)...)
		}
		return q.Negative(dnsmessage.RCodeNameError, append([]dnsmessage.Resource{soa}, padding...)...)
	})
}

// It is not parallel, because it measures the memory of the whole process.
func TestFloodedCacheTakesNoMoreMemoryThanItsLimit(t *testing.T) {
	const limit = 512 << 10
	a := answererOf(t, io.Discard, paddedUpstream(t))
	a.cache = newCache(limit)
	heap := func() int {
		var stats runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return int(stats.HeapAlloc)
	}
	a.Answer(question("a.example."))
	before := heap()
	for i := 0; a.cache.recent.Len() == i+1; i++ {
		kind := []string{"a", "n"}[i%2]
		if got := a.Answer(question(fmt.Sprintf("%s%d.example.", kind, i))); len(got.Answer)+len(got.Authority) != 1 {
			t.Fatalf("answered %s with %d and %d records", got.Code, len(got.Answer), len(got.Authority))
		}
	}
	taken := heap() - before
	t.Logf("%d entries take %d bytes of %d", a.cache.recent.Len(), taken, limit)
	if taken > limit*5/4 {
		t.Errorf("the full cache takes %d bytes, and its limit is %d", taken, limit)
	}
	runtime.KeepAlive(a)
}

func TestOnlyUpstreamIsStillAskedWhileItIsOutOfUse(t *testing.T) {
	t.Parallel()
	server, answered := startFlaky(t)
	var log harness.LogBuffer
	a := answererOf(t, &log, server)
	a.attemptTimeout, a.upstreams.checkTimeout = 300*time.Millisecond, 300*time.Millisecond
	if got := a.Answer(question("lost.example.")); got.Code != wire.ServerFailure {
		t.Fatalf("answered %+v", got)
	}
	log.Require(t, "an upstream is out of use")
	requireAnswer(t, a, "www.example.")
	if got := answered.Load(); got != 1 {
		t.Errorf("it answered %d questions, want 1", got)
	}
	if strings.Contains(log.String(), "in use again") {
		t.Error("it was in use again")
	}
}

func TestUpstreamOutOfUseIsAskedAfterTheOthers(t *testing.T) {
	t.Parallel()
	flaky, answered := startFlaky(t)
	a := answererOf(t, io.Discard, flaky, startWorking(t))
	a.attemptTimeout = 300 * time.Millisecond
	requireAnswer(t, a, "before.example.")
	if got := answered.Load(); got != 1 {
		t.Fatalf("the first upstream answered %d questions, want 1", got)
	}
	requireAnswer(t, a, "lost.example.")
	requireAnswer(t, a, "after.example.")
	if got := answered.Load(); got != 1 {
		t.Errorf("out of use, it answered %d more questions", got-1)
	}
}

func TestUpstreamThatWasDeletedWhileOutOfUseStartsAfresh(t *testing.T) {
	t.Parallel()
	flaky, answered := startFlaky(t)
	working := startWorking(t)
	var deleted atomic.Bool
	noticed := make(chan struct{}, 100)
	a := answererWith(t, io.Discard, testSettings{defaults: func() []wire.Server {
		if deleted.Load() {
			noticed <- struct{}{}
			return []wire.Server{working}
		}
		return []wire.Server{flaky, working}
	}})
	a.attemptTimeout, a.upstreams.checkTimeout = 300*time.Millisecond, 300*time.Millisecond
	requireAnswer(t, a, "lost.example.")
	// With no questions meanwhile, only the check can notice the deletion.
	deleted.Store(true)
	select {
	case <-noticed:
	case <-time.After(30 * time.Second):
		t.Fatal("no check noticed that the upstream was deleted")
	}
	deleted.Store(false)
	requireAnswer(t, a, "again.example.")
	if got := answered.Load(); got != 1 {
		t.Errorf("the upstream that is configured again answered %d questions, want 1", got)
	}
}

func TestUpstreamThatPassesChecksButIgnoresQuestionsStaysOutOfUseForLonger(t *testing.T) {
	t.Parallel()
	var ignored atomic.Int32
	deaf := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() {
			return q.Reply()
		}
		ignored.Add(1)
		return nil
	})
	var log harness.LogBuffer
	a := answererOf(t, &log, deaf, startWorking(t))
	a.attemptTimeout = 300 * time.Millisecond
	for i, start := 0, time.Now(); !strings.Contains(log.String(), "out of use"); i++ {
		if time.Since(start) > 30*time.Second {
			t.Fatal("the upstream never stays out of use")
		}
		requireAnswer(t, a, fmt.Sprintf("before%d.example.", i))
		time.Sleep(time.Millisecond)
	}
	before := ignored.Load()
	for i := range 20 {
		requireAnswer(t, a, fmt.Sprintf("after%d.example.", i))
	}
	if got := ignored.Load(); got != before {
		t.Errorf("it was asked %d more questions", got-before)
	}
}

func TestUpstreamThatIgnoresAQuestionNowAndThenIsNotHeldOutOfUse(t *testing.T) {
	t.Parallel()
	var answered atomic.Int32
	lossy := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if strings.HasPrefix(q.Name(), "lost") {
			return nil
		}
		if !q.IsCheck() {
			answered.Add(1)
		}
		return q.Reply(addressOf(q.Questions[0].Name))
	})
	var log harness.LogBuffer
	a := answererOf(t, &log, lossy, startWorking(t))
	a.attemptTimeout = 300 * time.Millisecond
	for round := range maxIgnored + 1 {
		requireAnswer(t, a, fmt.Sprintf("lost%d.example.", round))
		before := answered.Load()
		for i, start := 0, time.Now(); answered.Load() == before; i++ {
			if time.Since(start) > 30*time.Second {
				t.Fatalf("after %d ignored questions it is not asked again", round+1)
			}
			requireAnswer(t, a, fmt.Sprintf("www%d-%d.example.", round, i))
			time.Sleep(time.Millisecond)
		}
	}
	if strings.Contains(log.String(), errIgnores.Error()) {
		t.Errorf("it was held out of use: %s", log.String())
	}
}

func TestUpstreamOutOfUseIsReachedWhenAllOthersAreSilent(t *testing.T) {
	t.Parallel()
	flaky, answered := startFlaky(t)
	servers := []wire.Server{flaky}
	for range 3 {
		servers = append(servers, startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
			if !strings.HasPrefix(q.Name(), "lost") {
				return nil
			}
			return q.Reply(addressOf(q.Questions[0].Name))
		}))
	}
	a := answererOf(t, io.Discard, servers...)
	a.answerTimeout, a.attemptTimeout = 1600*time.Millisecond, 600*time.Millisecond
	requireAnswer(t, a, "lost.example.")
	requireAnswer(t, a, "www.example.")
	if got := answered.Load(); got != 1 {
		t.Errorf("the upstream out of use answered %d questions, want 1", got)
	}
}

func TestUnusableAnswerDoesNotTakeAnUpstreamOutOfUse(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	unusable := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() {
			return nil
		}
		asked.Add(1)
		return q.Reply(dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.UnknownResource{Type: dnsmessage.TypeA, Data: []byte{1, 2, 3}},
		})
	})
	a := answererOf(t, io.Discard, unusable, startWorking(t))
	for i := range 3 {
		requireAnswer(t, a, fmt.Sprintf("www%d.example.", i))
	}
	if got := asked.Load(); got != 3 {
		t.Errorf("it was asked %d of 3 questions", got)
	}
}

func TestLosingTheLastEncryptedUpstreamIsLoggedOnce(t *testing.T) {
	t.Parallel()
	const warning = "no encrypted default upstream is left"
	working := startWorking(t)
	encrypted := working
	encrypted.Protocol, encrypted.TLSName = wire.DoT, "dns.example"
	var servers atomic.Pointer[[]wire.Server]
	servers.Store(&[]wire.Server{working})
	var log harness.LogBuffer
	a := answererWith(t, &log, testSettings{defaults: func() []wire.Server { return *servers.Load() }})
	requireAnswer(t, a, "plain.example.")
	servers.Store(&[]wire.Server{encrypted, working})
	requireAnswer(t, a, "mixed.example.")
	if strings.Contains(log.String(), warning) {
		t.Errorf("it was logged too early: %s", log.String())
	}
	servers.Store(&[]wire.Server{working})
	for i := range 2 {
		requireAnswer(t, a, fmt.Sprintf("after%d.example.", i))
	}
	if logged := strings.Count(log.String(), warning); logged != 1 {
		t.Errorf("it was logged %d times, want once: %s", logged, log.String())
	}
}
