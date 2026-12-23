package benchmark

import (
	"cmp"
	"flag"
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/load"
)

// What the node takes, as a multiple of what the reference takes. Each limit is two
// to three times what was measured, so that only a large regression fails.
const (
	queryLimit     = 5.0
	queryTimeLimit = 4.0
	startLimit     = 20.0
	changeLimit    = 1.2
)

const (
	comparedRounds  = 5
	comparedQueries = 60_000
	comparedChanges = 1000
)

var regressions = flag.Bool("regressions", false, "compare what the node costs with a simple server on the same machine")

func TestCostsHaveNotGrownMuch(t *testing.T) {
	if !*regressions {
		t.Skip("only with -regressions, because other tests at the same time would disturb it")
	}
	n := startNode(t)
	n.fillHistory()
	n.fillCache()
	n.replaceBlocklist()
	n.requireMemory("Memory at most, with a replacement")
	r := startReference(t, n)
	n.restart()
	requireCost(t, "CPU time for a start", cpuTime(t, n.PID()), cpuTime(t, r.pid()), startLimit)
	n.connect()
	n.warmUp()

	var queries, simplest []cost
	var changes []time.Duration
	for range comparedRounds {
		queries = append(queries, costOfQueries(t, n.PID(), n.DNSAddresses[0], n.questions))
		simplest = append(simplest, costOfQueries(t, r.pid(), r.address, r.questions))
		changes = append(changes, n.costOfChanges())
	}
	query, simple := median(queries), median(simplest)
	requireCost(t, "CPU time for queries", query.cpu, simple.cpu, queryLimit)
	requireCost(t, "Time for queries", query.elapsed, simple.elapsed, queryTimeLimit)
	slices.Sort(changes)
	requireCost(t, "CPU time for changes", changes[len(changes)/2], simple.cpu, changeLimit)
}

type cost struct{ cpu, elapsed time.Duration }

// median takes each measure by itself.
func median(all []cost) (middle cost) {
	slices.SortFunc(all, func(a, b cost) int { return cmp.Compare(a.cpu, b.cpu) })
	middle.cpu = all[len(all)/2].cpu
	slices.SortFunc(all, func(a, b cost) int { return cmp.Compare(a.elapsed, b.elapsed) })
	middle.elapsed = all[len(all)/2].elapsed
	return middle
}

func requireCost(t *testing.T, what string, node, simplest time.Duration, limit float64) {
	t.Helper()
	if simplest == 0 {
		t.Fatalf("%s: the reference took no time", what)
	}
	times := float64(node) / float64(simplest)
	report(what, "%.2f times the reference, at most %.1f (%s and %s)", times, limit, node.Round(time.Millisecond), simplest.Round(time.Millisecond))
	if times > limit {
		t.Errorf("%s was %.2f times as much as the reference, over %.1f", what, times, limit)
	}
}

func costOfQueries(t *testing.T, pid int, address string, questions []load.Question) cost {
	t.Helper()
	before := cpuTime(t, pid)
	r, err := load.AtOnce(t.Context(), address, questions, comparedQueries, flatOutOpen)
	if err != nil || r.Answered() != r.Asked {
		t.Fatalf("not every question was answered: %v, %s", err, r)
	}
	return cost{cpuTime(t, pid) - before, r.Elapsed}
}

// costOfChanges is for making and deleting record sets in the zone with all the others.
func (n *node) costOfChanges() time.Duration {
	n.t.Helper()
	before := cpuTime(n.t, n.PID())
	n.inParallel(comparedChanges/2, func(i int) error {
		id, err := n.createRecordSet(client.RecordSetSettings{Name: "changing-" + localName(i), Type: "A", Ttl: 60, Values: []string{"10.1.0.1"}})
		if err != nil {
			return err
		}
		return n.deleteRecordSet(id)
	})
	return cpuTime(n.t, n.PID()) - before
}
