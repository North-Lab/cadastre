// Package benchmark measures a real node that has everything that the release
// targets assume.
package benchmark

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
	"github.com/North-Lab/cadastre/internal/load"
)

// The release targets of the Spec that no other test measures.
const (
	rateTarget    = 20_000
	latencyTarget = time.Millisecond
	startTarget   = 5 * time.Second
	mostCPUs      = 2
)

const (
	changesPerSecond = 50
	flatOutQuestions = 200_000
	flatOutOpen      = 64
)

var (
	targets  = flag.Bool("targets", false, "measure the release targets, on a machine that does nothing else")
	duration = flag.Duration("each", 10*time.Second, "how long each measurement at a fixed rate takes")
)

func TestMain(m *testing.M) {
	if list := os.Getenv(referenceList); list != "" {
		fmt.Fprintln(os.Stderr, "the reference stopped:", serveReference(list))
		os.Exit(1)
	}
	harness.Main(m)
}

func TestReleaseTargets(t *testing.T) {
	if !*targets {
		t.Skip("only with -targets, because the result depends on the machine")
	}
	if cpus := runtime.NumCPU(); cpus > mostCPUs {
		t.Fatalf("the targets are for %d CPUs, and this machine has %d: put `taskset -c 0,1` before the command", mostCPUs, cpus)
	}
	n := startNode(t)
	n.fillHistory()
	n.fillCache()
	report("Machine", "%s", machine(t))
	report("State", "%d blocked domains, %d record sets, %.0f MiB on disk, %.0f MiB in the cache",
		harness.BlockedDomainsTarget, localNames, n.diskMiB(), n.metric("cadastre_cache_bytes")/(1<<20))

	r, err := load.AtOnce(t.Context(), n.DNSAddresses[0], n.questions, flatOutQuestions, flatOutOpen)
	if err != nil {
		t.Fatal(err)
	}
	report("As fast as possible", "%s", r)
	if r.Answered() != r.Asked || r.Rate() < rateTarget {
		t.Errorf("that is not an answer to every question, at %d a second", rateTarget)
	}

	n.requireFast("At the target rate", func(context.Context) {})
	changes := 0
	started := time.Now()
	n.requireFast("With steady changes", func(ctx context.Context) { changes = n.changeSteadily(ctx) })
	rate := float64(changes) / time.Since(started).Seconds()
	report("Changes at the same time", "%.1f a second", rate)
	if rate < .9*changesPerSecond {
		t.Errorf("that is not the %d a second that were wanted", changesPerSecond)
	}
	replaced := 0
	r = n.steadily(func(ctx context.Context) {
		for ctx.Err() == nil {
			n.replaceBlocklist()
			replaced++
		}
	})
	report("While the blocklist is replaced", "%s (%d times)", r, replaced)
	if lost := n.metric(`cadastre_events_lost_total{consumer="metrics"}`); lost != 0 {
		t.Errorf("the metrics missed %.0f events", lost)
	}
	n.requireMemory("Memory at most, with replacements")

	took := n.restart()
	report("First answers after a start", "%s", took.Round(time.Millisecond))
	if took > startTarget {
		t.Errorf("that is over %s", startTarget)
	}
	n.requireMemory("Memory at most, after a start")
}

func report(what, format string, values ...any) {
	fmt.Printf("%-34s %s\n", what, fmt.Sprintf(format, values...))
}

// steadily asks at the target rate while something else goes on.
func (n *node) steadily(meanwhile func(ctx context.Context)) load.Result {
	n.t.Helper()
	ctx, stop := context.WithCancel(n.t.Context())
	var asking sync.WaitGroup
	var r load.Result
	var err error
	asking.Go(func() {
		defer stop()
		r, err = load.Steadily(n.t.Context(), n.DNSAddresses[0], n.questions, rateTarget, *duration)
	})
	meanwhile(ctx)
	asking.Wait()
	if err != nil {
		n.t.Fatal(err)
	}
	if r.Answered() != r.Asked {
		n.t.Errorf("not every question was answered: %s", r)
	}
	return r
}

func (n *node) requireFast(what string, meanwhile func(ctx context.Context)) {
	n.t.Helper()
	r := n.steadily(meanwhile)
	report(what, "%s", r)
	if within := r.Within(.99); within > latencyTarget {
		n.t.Errorf("99%% came within %s, over %s", within, latencyTarget)
	}
}

// changeSteadily changes a record set that no question is about, and returns how often.
func (n *node) changeSteadily(ctx context.Context) (changes int) {
	n.t.Helper()
	settings := client.RecordSetSettings{Name: fmt.Sprintf("changing-%d.home.arpa.", time.Now().UnixNano()), Type: "A", Ttl: 60, Values: []string{"10.1.0.1"}}
	id, err := n.createRecordSet(settings)
	if err != nil {
		n.t.Fatal(err)
	}
	next := time.NewTicker(time.Second / changesPerSecond)
	defer next.Stop()
	for ; ctx.Err() == nil; changes++ {
		settings.Values = []string{localAddress(changes).String()}
		if err := n.replaceRecordSet(id, settings); err != nil {
			n.t.Fatal(err)
		}
		<-next.C
	}
	return changes
}

// restart returns how long it takes from starting the node until it has answered
// about a local and a blocked name.
func (n *node) restart() time.Duration {
	n.t.Helper()
	n.Stop()
	questions := []load.Question{n.question(localName(0), localAddress(0)), n.question(blockedName(0, 0)+".", zeroAddress)}
	started := time.Now()
	n.StartUnready()
	for {
		r, err := load.AtOnce(n.t.Context(), n.DNSAddresses[0], questions, len(questions), 1)
		if err == nil && r.Answered() == len(questions) {
			return time.Since(started)
		}
		if time.Since(started) > 10*startTarget {
			n.t.Fatalf("there is still no answer: %v, %s", err, r)
		}
	}
}

func (n *node) requireMemory(what string) {
	n.t.Helper()
	peak := n.PeakMemory()
	report(what, "%d MiB", peak>>20)
	if peak > harness.MemoryTarget {
		n.t.Errorf("that is over %d MiB", harness.MemoryTarget>>20)
	}
}
