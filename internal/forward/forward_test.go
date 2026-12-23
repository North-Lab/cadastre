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

	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

func startUpstream(t *testing.T, answer func(harness.UpstreamQuery) *dnsmessage.Message) netip.AddrPort {
	t.Helper()
	return netip.MustParseAddrPort(harness.StartUpstream(t, answer))
}

func answererOf(t *testing.T, log io.Writer, server netip.AddrPort) *Answerer {
	t.Helper()
	return New(t.Context(), func() []netip.AddrPort { return []netip.AddrPort{server} }, slog.New(slog.NewTextHandler(log, nil)))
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
	if got := a.Answer(question("more.example.")); got.Code != wire.ServerFailure {
		t.Errorf("a question beyond the limit answers %+v", got)
	}
	if got := a.Answer(question("cached.example.")); len(got.Answer) != 1 {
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

func TestProblemIsLoggedAgainAfterAWhile(t *testing.T) {
	t.Parallel()
	var problem throttle
	start := time.Now()
	for _, test := range []struct {
		after time.Duration
		want  bool
	}{
		{0, true},
		{logEvery - time.Nanosecond, false},
		{logEvery, true},
		{2*logEvery - time.Nanosecond, false},
		{2 * logEvery, true},
	} {
		if got := problem.allows(start.Add(test.after)); got != test.want {
			t.Errorf("after %s it is logged: %v, want %v", test.after, got, test.want)
		}
	}
}

// paddedUpstream sends as many unrelated records as fit with each answer: with
// an address for names that start with a, and with an SOA for all others.
func paddedUpstream(t *testing.T) netip.AddrPort {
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
