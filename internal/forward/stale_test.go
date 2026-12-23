package forward

import (
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/wire"
)

func soaOf(zone string, ttl uint32) dnsmessage.Resource {
	return dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(zone), Class: dnsmessage.ClassINET, TTL: ttl},
		Body:   &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns." + zone), MBox: dnsmessage.MustNewName("joe." + zone), MinTTL: ttl},
	}
}

// changing is an upstream that answers differently during a test. While reply
// is nil it is silent. asked does not count checks.
type changing struct {
	reply atomic.Pointer[func(harness.UpstreamQuery) *dnsmessage.Message]
	asked atomic.Int32
}

func (c *changing) set(reply func(harness.UpstreamQuery) *dnsmessage.Message) { c.reply.Store(&reply) }

func silent(harness.UpstreamQuery) *dnsmessage.Message { return nil }

func withTTL(ttl uint32) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message {
		r := addressOf(q.Questions[0].Name)
		r.Header.TTL = ttl
		m := q.Reply(r)
		if strings.HasPrefix(q.Name(), "gone") {
			m = q.Negative(dnsmessage.RCodeNameError, soaOf("example.", ttl))
		}
		m.AuthenticData = true
		return m
	}
}

// startStale returns an answerer that has an answer past its TTL for each name.
func startStale(t *testing.T, maxStale time.Duration, names ...string) (*Answerer, *changing) {
	t.Helper()
	upstream := &changing{}
	upstream.set(withTTL(1))
	server := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if !q.IsCheck() {
			upstream.asked.Add(1)
		}
		return (*upstream.reply.Load())(q)
	})
	a := answererWith(t, io.Discard, testSettings{defaults: func() []wire.Server { return []wire.Server{server} }, maxStale: maxStale})
	a.attemptTimeout, a.upstreams.checkTimeout = 200*time.Millisecond, 200*time.Millisecond
	for _, name := range names {
		if got := a.Answer(question(name)); got.Code == wire.ServerFailure {
			t.Fatalf("%s answered %+v", name, got)
		}
	}
	endTTLs(a)
	upstream.asked.Store(0)
	return a, upstream
}

// endTTLs makes everything in the cache older by its own TTL.
func endTTLs(a *Answerer) {
	a.cache.mu.Lock()
	defer a.cache.mu.Unlock()
	for _, element := range a.cache.entries {
		e := element.Value.(*entry)
		e.stored = e.stored.Add(-e.lifetime)
	}
}

func requireTTL(t *testing.T, got wire.Response, code wire.Code, ttl uint32) {
	t.Helper()
	records := append(got.Answer, got.Authority...)
	if got.Code != code || len(records) != 1 || records[0].TTL != ttl {
		t.Errorf("answered %+v, want %s with the TTL %d", got, code, ttl)
	}
}

func TestExpiredAnswersAreUsedWhileNoUpstreamAnswers(t *testing.T) {
	t.Parallel()
	for reason, reply := range map[string]func(harness.UpstreamQuery) *dnsmessage.Message{
		"silent": silent,
		"failing": func(q harness.UpstreamQuery) *dnsmessage.Message {
			return q.Negative(dnsmessage.RCodeServerFailure)
		},
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			a, upstream := startStale(t, time.Hour, "www.example.", "gone.example.")
			upstream.set(reply)
			for range 2 {
				got := a.Answer(question("www.example."))
				requireTTL(t, got, wire.Success, staleTTL)
				if got.AuthenticatedData {
					t.Error("the upstream's verdict is passed on after its time")
				}
				requireTTL(t, a.Answer(question("gone.example.")), wire.NameError, staleTTL)
			}
			if got := a.Answer(question("new.example.")); got.Code != wire.ServerFailure {
				t.Errorf("a name that was never asked answered %+v", got)
			}
			unasked := question("www.example.")
			unasked.RecursionDesired = false
			if got := a.Answer(unasked); got.Code != wire.Refused {
				t.Errorf("a question without recursion answered %+v", got)
			}
		})
	}
}

func TestExpiredAnswerIsNotUsedWhenAnUpstreamAnswers(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	upstream.set(withTTL(77))
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, 77)
}

func TestAnswersAreNotUsedAfterTheirExpiryWhenTheSettingForbidsIt(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, 0, "www.example.")
	upstream.set(silent)
	if got := a.Answer(question("www.example.")); got.Code != wire.ServerFailure {
		t.Errorf("answered %+v", got)
	}
}

func TestFailedRefreshIsTriedAgainOnlyAfterAWhile(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	a.recheckDelay = time.Hour
	upstream.set(func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Negative(dnsmessage.RCodeServerFailure) })
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	asked := upstream.asked.Load()
	upstream.set(withTTL(77))
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	if got := upstream.asked.Load(); got != asked {
		t.Errorf("the upstream was asked %d more times", got-asked)
	}
}

func TestFreshAnswerReplacesTheStaleOneOnceAnUpstreamReturns(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	a.recheckDelay = 50 * time.Millisecond
	upstream.set(silent)
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	upstream.set(withTTL(77))
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if got := a.Answer(question("www.example.")); got.Answer[0].TTL > staleTTL {
			return
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal("the stale answer was never replaced")
		}
	}
}

func TestSlowRefreshIsNotWaitedForButStillLands(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	a.attemptTimeout, a.answerTimeout = time.Hour, time.Hour
	a.patience = 50 * time.Millisecond
	release := make(chan struct{})
	upstream.set(func(q harness.UpstreamQuery) *dnsmessage.Message {
		<-release
		return withTTL(77)(q)
	})
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	if len(a.waiting) != 1 {
		t.Errorf("%d questions count as waiting, want the one that is still asked", len(a.waiting))
	}
	close(release)
	for start := time.Now(); len(a.waiting) > 0; time.Sleep(time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			t.Fatal("the refresh never ended")
		}
	}
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, 77)
	if got := upstream.asked.Load(); got != 1 {
		t.Errorf("the upstream was asked %d times, want once", got)
	}
}

// The upstream never answers in this test, so only the patience ends the wait.
func TestClientWaitsAsLongAsTheRFCRecommendsForAFreshAnswer(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	a.attemptTimeout, a.answerTimeout = time.Hour, time.Hour
	upstream.set(silent)
	start := time.Now()
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	if passed := time.Since(start); passed < 1800*time.Millisecond || passed > 4*time.Second {
		t.Errorf("the stale answer took %s, want 1.8 seconds", passed)
	}
}

func TestUpstreamThatWorksIsWaitedForWhileAnotherIsOutOfUse(t *testing.T) {
	t.Parallel()
	a, first := startStale(t, time.Hour, "www.example.")
	first.set(silent)
	second := startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		time.Sleep(50 * time.Millisecond)
		return withTTL(77)(q)
	})
	both := []wire.Server{a.settings.Servers()[0].Server, second}
	settings := testSettings{defaults: func() []wire.Server { return both }, maxStale: time.Hour}
	a.settings, a.upstreams.settings = settings, settings
	requireAnswer(t, a, "lost.example.")
	a.patience = time.Hour
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, 77)
}

func TestLaterDenialOfANameIsUsedInPlaceOfAnOlderAnswer(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	upstream.set(func(q harness.UpstreamQuery) *dnsmessage.Message {
		return q.Negative(dnsmessage.RCodeNameError, soaOf("example.", 1))
	})
	ofOtherType := question("www.example.")
	ofOtherType.Type = wire.TypeAAAA
	if got := a.Answer(ofOtherType); got.Code != wire.NameError {
		t.Fatalf("answered %+v", got)
	}
	endTTLs(a)
	upstream.set(silent)
	requireTTL(t, a.Answer(question("www.example.")), wire.NameError, staleTTL)
}

func TestNothingIsWaitedForWhileEveryUpstreamIsOutOfUse(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.", "other.example.")
	a.patience, a.attemptTimeout = time.Hour, 200*time.Millisecond
	upstream.set(silent)
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
	a.attemptTimeout, a.answerTimeout = time.Hour, time.Hour
	requireTTL(t, a.Answer(question("other.example.")), wire.Success, staleTTL)
}

// Some private servers ignore the question that a check asks.
func TestUpstreamThatOnlyFailsChecksIsStillWaitedFor(t *testing.T) {
	t.Parallel()
	a, upstream := startStale(t, time.Hour, "www.example.")
	upstream.set(silent)
	if got := a.Answer(question("lost.example.")); got.Code != wire.ServerFailure {
		t.Fatalf("answered %+v", got)
	}
	upstream.set(func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() {
			return nil
		}
		return withTTL(77)(q)
	})
	requireAnswer(t, a, "new.example.")
	a.patience = time.Hour
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, 77)
}

func TestExpiredAnswerIsUsedWhenTooManyQuestionsWait(t *testing.T) {
	t.Parallel()
	a, _ := startStale(t, time.Hour, "www.example.")
	a.waiting = make(chan struct{})
	requireTTL(t, a.Answer(question("www.example.")), wire.Success, staleTTL)
}

func TestLaterAnswerReplacesAnExpiredOneEvenIfItMayNotBeKept(t *testing.T) {
	t.Parallel()
	for name, reply := range map[string]func(harness.UpstreamQuery) *dnsmessage.Message{
		"a TTL of 0": withTTL(0),
		"a name error without an SOA": func(q harness.UpstreamQuery) *dnsmessage.Message {
			return q.Negative(dnsmessage.RCodeNameError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, upstream := startStale(t, time.Hour, "www.example.", "gone.example.")
			upstream.set(reply)
			a.Answer(question("www.example."))
			a.Answer(question("gone.example."))
			upstream.set(silent)
			for _, asked := range []string{"www.example.", "gone.example."} {
				if got := a.Answer(question(asked)); got.Code != wire.ServerFailure {
					t.Errorf("%s answered %+v", asked, got)
				}
			}
		})
	}
}

func TestExpiredEntriesAreStaleUntilTheMaximumAge(t *testing.T) {
	t.Parallel()
	record := text(t, "a.", 5, "x")
	synctest.Test(t, func(t *testing.T) {
		c := newCache(1 << 20)
		k, failed := key{name: "a."}, key{name: "b."}
		c.put(k, wire.Response{Answer: []wire.Record{record}}, 5)
		c.put(failed, wire.Response{Code: wire.ServerFailure}, 1)
		is := func(after string, fresh, stale bool) {
			t.Helper()
			_, gotFresh := c.get(k)
			_, gotStale := c.stale(k, time.Minute)
			if gotFresh != fresh || gotStale != stale {
				t.Errorf("%s: fresh %v and stale %v, want %v and %v", after, gotFresh, gotStale, fresh, stale)
			}
		}
		time.Sleep(5*time.Second - 1)
		is("before the TTL ends", true, false)
		time.Sleep(1)
		is("when the TTL ends", false, true)
		if _, ok := c.stale(failed, time.Minute); ok {
			t.Error("a failure is used after its time")
		}
		time.Sleep(time.Minute - 1)
		is("before the maximum age", false, true)
		time.Sleep(1)
		is("at the maximum age", false, false)
		if c.size != 0 {
			t.Errorf("the entries that are of no more use take %d bytes", c.size)
		}
	})
}
