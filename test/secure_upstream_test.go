package test

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const tlsName = "dns.example"

var secureProtocols = []string{"dot", "doh"}

type secureUpstream struct {
	*harness.SecureUpstream
	fakeUpstream
	protocol string
}

func startSecureUpstream(t *testing.T, protocol, certificateName string, answer func(harness.UpstreamQuery) *dnsmessage.Message) *secureUpstream {
	t.Helper()
	u := &secureUpstream{protocol: protocol}
	u.SecureUpstream = harness.StartSecureUpstream(t, protocol, certificateName, u.recording(answer))
	return u
}

func (u *secureUpstream) settings(name string) client.UpstreamSettings {
	protocol := client.UpstreamSettingsProtocol(u.protocol)
	certificateName := tlsName
	return client.UpstreamSettings{Name: name, Address: u.Address, Protocol: &protocol, TlsName: &certificateName}
}

func startTrusting(t *testing.T, upstreams ...*secureUpstream) *harness.Node {
	t.Helper()
	config := harness.NewConfig(t)
	var trusted []*harness.SecureUpstream
	for _, u := range upstreams {
		trusted = append(trusted, u.SecureUpstream)
	}
	config.Trust(t, trusted...)
	return harness.Start(t, config)
}

func answerWith(last byte) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(addressRecord(q.Name(), 60, last)) }
}

func forEachSecureProtocol(t *testing.T, test func(t *testing.T, protocol string)) {
	t.Parallel()
	for _, protocol := range secureProtocols {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			test(t, protocol)
		})
	}
}

func TestQuestionsToAnEncryptedUpstreamShareAConnection(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		const questions = 20
		upstream := startSecureUpstream(t, protocol, tlsName, answerWith(1))
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		requireAnswer(t, clientQuery{name: "first.example."}.ask(t, node), "first.example. 60 A 192.0.2.1")
		var asking sync.WaitGroup
		for i := range questions {
			asking.Go(func() {
				name := fmt.Sprintf("host%d.example.", i)
				requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
			})
		}
		asking.Wait()
		upstream.requireQueries(t, "different names", questions+1)
		if got := upstream.Connections(); got != 1 {
			t.Errorf("the node opened %d connections, want 1", got)
		}
		for _, q := range upstream.queries() {
			if q.Network != protocol {
				t.Errorf("asked over %s", q.Network)
			}
		}
	})
}

func TestBurstOfQuestionsOpensFewConnections(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		upstream := startSecureUpstream(t, protocol, tlsName, answerWith(1))
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		var asking sync.WaitGroup
		for i := range 50 {
			asking.Go(func() {
				name := fmt.Sprintf("host%d.example.", i)
				requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
			})
		}
		asking.Wait()
		if got := upstream.Connections(); got > 4 {
			t.Errorf("the node opened %d connections", got)
		}
	})
}

func TestConnectionThatTakesLongToOpenServesLaterQuestions(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		upstream := startSecureUpstream(t, protocol, tlsName, answerWith(1))
		upstream.HandshakeDelay.Store(int64(2500 * time.Millisecond))
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		start := time.Now()
		for i := 0; ; i++ {
			if got := (clientQuery{name: fmt.Sprintf("host%d.example.", i)}).ask(t, node); len(got.Answers) == 1 {
				break
			}
			if time.Since(start) > 15*time.Second {
				t.Fatal("the upstream was never usable")
			}
		}
	})
}

func TestDoHUpstreamWithoutHTTP2AnswersManyQuestionsAtOnce(t *testing.T) {
	t.Parallel()
	const questions = 20
	var arrived atomic.Int32
	all := make(chan struct{})
	upstream := startSecureUpstream(t, harness.DoHWithoutHTTP2, tlsName, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if strings.HasPrefix(q.Name(), "slow") {
			if arrived.Add(1) == questions {
				close(all)
			}
			<-all
		}
		return answerWith(1)(q)
	})
	upstream.protocol = "doh"
	node := startTrusting(t, upstream)
	createUpstreamWith(t, node, upstream.settings("secure"))
	requireAnswer(t, clientQuery{name: "first.example."}.ask(t, node), "first.example. 60 A 192.0.2.1")
	var asking sync.WaitGroup
	for i := range questions {
		asking.Go(func() {
			name := fmt.Sprintf("slow%d.example.", i)
			requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
		})
	}
	asking.Wait()
}

func TestSlowAnswerDoesNotHoldBackOthersOnItsConnection(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		arrived, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		upstream := startSecureUpstream(t, protocol, tlsName, func(q harness.UpstreamQuery) *dnsmessage.Message {
			if q.Name() == "slow.example." {
				// A node asks a silent upstream again.
				once.Do(func() { close(arrived) })
				<-release
			}
			return answerWith(1)(q)
		})
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		var asking sync.WaitGroup
		asking.Go(func() {
			requireAnswer(t, clientQuery{name: "slow.example."}.ask(t, node), "slow.example. 60 A 192.0.2.1")
		})
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the slow question never reached the upstream")
		}
		requireAnswer(t, clientQuery{name: "fast.example."}.ask(t, node), "fast.example. 60 A 192.0.2.1")
		close(release)
		asking.Wait()
	})
}

func TestConnectionsClosedByTheUpstreamFailNoQuestion(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		upstream := startSecureUpstream(t, protocol, tlsName, answerWith(1))
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		for i := range 20 {
			name := fmt.Sprintf("host%d.example.", i)
			requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.1")
			upstream.CloseConnections()
			if i%2 == 0 {
				// The node may notice before the next question or while it sends it.
				time.Sleep(30 * time.Millisecond)
			}
		}
		if strings.Contains(node.Log(), "no upstream answered") {
			t.Error("a question failed")
		}
	})
}

func TestConnectionThatWentDeadIsReplaced(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		var dead atomic.Bool
		upstream := startSecureUpstream(t, protocol, tlsName, func(q harness.UpstreamQuery) *dnsmessage.Message {
			if dead.Load() && q.Connection == 1 {
				return nil
			}
			return answerWith(1)(q)
		})
		node := startTrusting(t, upstream)
		createUpstreamWith(t, node, upstream.settings("secure"))
		requireAnswer(t, clientQuery{name: "before.example."}.ask(t, node), "before.example. 60 A 192.0.2.1")
		dead.Store(true)
		start := time.Now()
		requireAnswer(t, clientQuery{name: "after.example."}.ask(t, node), "after.example. 60 A 192.0.2.1")
		if passed := time.Since(start); passed > 5*time.Second {
			t.Errorf("the answer took %s", passed)
		}
	})
}

func TestCertificateForAnotherNameIsAnErrorAndNothingIsAsked(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		wrong := startSecureUpstream(t, protocol, "other.example", answerWith(1))
		untrusted := startSecureUpstream(t, protocol, tlsName, answerWith(1))
		plain := startUpstream(t, answerWith(2))
		node := startTrusting(t, wrong)
		createUpstream(t, node, "plain", plain.address)
		for _, upstream := range []*secureUpstream{wrong, untrusted} {
			created := createUpstreamWith(t, node, upstream.settings("secure"))
			name := fmt.Sprintf("%s.example.", created.Id)
			if got := (clientQuery{name: name}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure || len(got.Answers) != 0 {
				t.Errorf("answered %+v", got)
			}
			upstream.requireQueries(t, "a certificate that does not fit", 0)
			if deleted, err := node.AdminClient().DeleteUpstreamWithResponse(t.Context(), created.Id); err != nil || deleted.StatusCode() != 204 {
				t.Fatalf("deleting answered %s, %v", deleted.Status(), err)
			}
		}
		plain.requireQueries(t, "while there was an encrypted upstream", 0)
		node.RequireLogged("x509: certificate is valid for")
		node.RequireLogged("an upstream is out of use")
	})
}

func TestPlainUpstreamIsAskedBesideAnEncryptedOneOnlyIfItSaysSo(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		secure := startSecureUpstream(t, protocol, tlsName, func(harness.UpstreamQuery) *dnsmessage.Message { return nil })
		plain := startUpstream(t, answerWith(2))
		node := startTrusting(t, secure)
		createUpstreamWith(t, node, secure.settings("secure"))
		created := createUpstream(t, node, "plain", plain.address)
		if got := (clientQuery{name: "www.example."}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure {
			t.Errorf("answered %+v", got)
		}
		plain.requireQueries(t, "without mixing", 0)
		mix := true
		changed, err := node.AdminClient().ReplaceUpstreamWithResponse(t.Context(), created.Id, client.UpstreamSettings{Name: "plain", Address: plain.address, MixWithEncrypted: &mix})
		if err != nil || changed.JSON200 == nil {
			t.Fatalf("answered %s, %v", changed.Body, err)
		}
		requireAnswer(t, clientQuery{name: "mixed.example."}.ask(t, node), "mixed.example. 60 A 192.0.2.2")
	})
}

func TestTimeInAnHTTPCacheCountsTowardsTheTTL(t *testing.T) {
	t.Parallel()
	upstream := startSecureUpstream(t, "doh", tlsName, answerWith(1))
	node := startTrusting(t, upstream)
	createUpstreamWith(t, node, upstream.settings("secure"))
	upstream.Age.Store(20)
	requireAnswer(t, clientQuery{name: "aged.example."}.ask(t, node), "aged.example. 40 A 192.0.2.1")
	upstream.Age.Store(1000)
	requireAnswer(t, clientQuery{name: "old.example."}.ask(t, node), "old.example. 0 A 192.0.2.1")
}

func TestDoHUpstreamIsAskedAtItsPath(t *testing.T) {
	t.Parallel()
	upstream := startSecureUpstream(t, "doh", tlsName, answerWith(1))
	node := startTrusting(t, upstream)
	settings := upstream.settings("secure")
	path := "/elsewhere"
	settings.Path = &path
	createUpstreamWith(t, node, settings)
	if got := (clientQuery{name: "www.example."}).ask(t, node); got.RCode != dnsmessage.RCodeServerFailure {
		t.Errorf("answered %+v", got)
	}
	node.RequireLogged("HTTP status 404")
}

func TestDoHUpstreamThatAnswersWithAnHTTPErrorIsOutOfUse(t *testing.T) {
	t.Parallel()
	broken := startSecureUpstream(t, "doh", tlsName, answerWith(1))
	working := startSecureUpstream(t, "doh", tlsName, answerWith(2))
	node := startTrusting(t, broken, working)
	settings := broken.settings("1")
	path := "/elsewhere"
	settings.Path = &path
	createUpstreamWith(t, node, settings)
	createUpstreamWith(t, node, working.settings("2"))
	for _, name := range []string{"first.example.", "later.example."} {
		requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.2")
	}
	node.RequireLogged("an upstream is out of use")
	for line := range strings.Lines(node.Log()) {
		if strings.Contains(line, "an upstream is out of use") && !strings.Contains(line, "HTTP status 404") {
			t.Errorf("the log does not give the HTTP status: %s", line)
		}
	}
}

func TestTruncatedAnswerFromAnEncryptedUpstreamIsNotUsed(t *testing.T) {
	forEachSecureProtocol(t, func(t *testing.T, protocol string) {
		truncating := startSecureUpstream(t, protocol, tlsName, func(q harness.UpstreamQuery) *dnsmessage.Message {
			m := answerWith(1)(q)
			m.Truncated = true
			return m
		})
		working := startSecureUpstream(t, protocol, tlsName, answerWith(2))
		node := startTrusting(t, truncating, working)
		createUpstreamWith(t, node, truncating.settings("1"))
		createUpstreamWith(t, node, working.settings("2"))
		requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 60 A 192.0.2.2")
		truncating.requireQueries(t, "a truncated answer", 1)
	})
}

func TestDoHAnswerThatIsNotADNSMessageIsNotUsed(t *testing.T) {
	t.Parallel()
	portal := startSecureUpstream(t, "doh", tlsName, answerWith(1))
	contentType := "text/html"
	portal.ContentType.Store(&contentType)
	working := startSecureUpstream(t, "doh", tlsName, answerWith(2))
	node := startTrusting(t, portal, working)
	createUpstreamWith(t, node, portal.settings("1"))
	createUpstreamWith(t, node, working.settings("2"))
	requireAnswer(t, clientQuery{name: "www.example."}.ask(t, node), "www.example. 60 A 192.0.2.2")
	portal.requireQueries(t, "an answer of another type", 1)
	node.RequireLogged("it answered with the type")
}

func TestFailingUpstreamIsOutOfUseUntilItRecovers(t *testing.T) {
	t.Parallel()
	for _, protocol := range append([]string{"plain"}, secureProtocols...) {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			var silent atomic.Bool
			answer := func(q harness.UpstreamQuery) *dnsmessage.Message {
				if silent.Load() {
					return nil
				}
				return answerWith(1)(q)
			}
			var first *fakeUpstream
			var node *harness.Node
			second := startUpstream(t, answerWith(2))
			if protocol == "plain" {
				first = startUpstream(t, answer)
				node = harness.Start(t, harness.NewConfig(t))
				createUpstream(t, node, "1", first.address)
			} else {
				secure := startSecureUpstream(t, protocol, tlsName, answer)
				first = &secure.fakeUpstream
				node = startTrusting(t, secure)
				createUpstreamWith(t, node, secure.settings("1"))
			}
			mix := true
			createUpstreamWith(t, node, client.UpstreamSettings{Name: "2", Address: second.address, MixWithEncrypted: &mix})

			requireAnswer(t, clientQuery{name: "before.example."}.ask(t, node), "before.example. 60 A 192.0.2.1")
			silent.Store(true)
			start := time.Now()
			requireAnswer(t, clientQuery{name: "failover.example."}.ask(t, node), "failover.example. 60 A 192.0.2.2")
			if passed := time.Since(start); passed > 4*time.Second {
				t.Errorf("moving to the other upstream took %s", passed)
			}
			asked := len(first.queries())
			start = time.Now()
			for i := range 20 {
				name := fmt.Sprintf("during%d.example.", i)
				requireAnswer(t, clientQuery{name: name}.ask(t, node), name+" 60 A 192.0.2.2")
			}
			if passed := time.Since(start); passed > time.Second {
				t.Errorf("20 questions while an upstream was silent took %s", passed)
			}
			first.requireQueries(t, "while it was silent", asked)

			// Its first check may still be on its way. If that got an answer, the log
			// would never say that the upstream was out of use, nor that it is back.
			node.RequireLogged("an upstream is out of use")
			silent.Store(false)
			start = time.Now()
			for i := 0; len(first.queries()) == asked; i++ {
				if time.Since(start) > 30*time.Second {
					t.Fatal("the upstream was never used again")
				}
				clientQuery{name: fmt.Sprintf("after%d.example.", i)}.ask(t, node)
				time.Sleep(20 * time.Millisecond)
			}
			node.RequireLogged("an upstream is in use again")
		})
	}
}
