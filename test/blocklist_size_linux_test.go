package test

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// The Spec's release targets are for this many domains.
const (
	manyDomains  = 500_000
	memoryTarget = 1 << 30
)

func manyLines(suffix string) string {
	var b strings.Builder
	for i := range manyDomains - 1 {
		fmt.Fprintf(&b, "0.0.0.0 host-%d.tracking-%d.%s\n", i, i%1000, suffix)
	}
	b.WriteString("always.example\n")
	return b.String()
}

// peakMemory is the most that the process ever had in RAM.
func peakMemory(t *testing.T, node *harness.Node) int {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", node.PID()))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(status)) {
		if fields := strings.Fields(line); fields[0] == "VmHWM:" {
			kilobytes, err := strconv.Atoi(fields[1])
			if err != nil {
				t.Fatal(err)
			}
			return kilobytes << 10
		}
	}
	t.Fatal("there is no VmHWM")
	return 0
}

func TestManyDomainsFitInMemoryAndUpdateWhileQueriesAreAnswered(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{"/big": manyLines("old.example")})
	node, _ := startForwarding(t, answerForLists)
	list := createBlocklist(t, node, "big", host.url("/big"))
	setDefaultPolicy(t, node, createPolicy(t, node, client.FilteringPolicySettings{Name: "p", BlocklistIds: &[]string{list.Id}}).Id)
	if got := download(t, node, list.Id); got.Domains != manyDomains {
		t.Fatalf("the status is %s", describe(got))
	}
	host.serve("/big", manyLines("new.example"))

	// Both versions have always.example, so its queries need the list all the time.
	var updated atomic.Bool
	var took []time.Duration
	var asking sync.WaitGroup
	asking.Go(func() {
		for !updated.Load() {
			started := time.Now()
			requireBlocked(t, node, stranger, map[string]bool{"always.example.": true})
			took = append(took, time.Since(started))
		}
	})
	started := time.Now()
	status := download(t, node, list.Id)
	updating := time.Since(started)
	updated.Store(true)
	asking.Wait()
	if status.Domains != manyDomains || lastError(status) != "" {
		t.Errorf("after the update, the status is %s", describe(status))
	}
	requireBlocked(t, node, stranger, map[string]bool{"host-499998.tracking-998.new.example.": true, "host-499998.tracking-998.old.example.": false})
	requireMemory := func(when string) {
		t.Helper()
		peak := peakMemory(t, node)
		t.Logf("%s, the node had taken at most %d MiB", when, peak>>20)
		if peak > memoryTarget {
			t.Errorf("%s, that is over the target", when)
		}
	}
	requireMemory("after an update")
	slices.Sort(took)
	t.Logf("%d queries during the update of %s: median %s, 99%% under %s, slowest %s", len(took), updating, took[len(took)/2], took[len(took)*99/100], took[len(took)-1])
	// A query that waited for the new version to be read or stored would take most of the
	// update. Both take longer on a busy machine.
	if len(took) < 100 || took[len(took)-1] > updating/4 {
		t.Error("the update paused or slowed the queries")
	}

	started = time.Now()
	node.Restart()
	t.Logf("a restart took %s", time.Since(started))
	requireBlocked(t, node, stranger, map[string]bool{"host-0.tracking-0.new.example.": true})
	requireMemory("after a restart")
}
