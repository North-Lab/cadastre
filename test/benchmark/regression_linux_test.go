package benchmark

import (
	"flag"
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/load"
)

// What the node costs, in CPU time and as a multiple of what the reference costs.
// Each limit is about twice what was measured, so that only a large regression fails.
const (
	queryLimit  = 5.0
	startLimit  = 3.0
	changeLimit = 1.2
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
	n.replaceBlocklist()
	n.requireMemory("Memory at most, with a replacement")
	r := startReference(t, n)
	n.restart()
	requireCost(t, "Start", cpuTime(t, n.PID()), cpuTime(t, r.pid()), startLimit)
	n.connect()
	n.warmUp()

	var queries, changes, reference []time.Duration
	for range comparedRounds {
		queries = append(queries, costOfQueries(t, n.PID(), n.DNSAddresses[0], n.questions))
		reference = append(reference, costOfQueries(t, r.pid(), r.address, r.questions))
		changes = append(changes, n.costOfChanges())
	}
	requireCost(t, "Queries", median(queries), median(reference), queryLimit)
	requireCost(t, "Changes, compared with queries", median(changes), median(reference), changeLimit)
}

func requireCost(t *testing.T, what string, node, reference time.Duration, limit float64) {
	t.Helper()
	if reference == 0 {
		t.Fatalf("%s: the reference used no CPU time", what)
	}
	times := float64(node) / float64(reference)
	report(what, "%.2f times the reference, at most %.1f (%s and %s of CPU time)", times, limit, node, reference)
	if times > limit {
		t.Errorf("%s cost %.2f times as much as the reference, over %.1f", what, times, limit)
	}
}

func median(all []time.Duration) time.Duration {
	slices.Sort(all)
	return all[len(all)/2]
}

func costOfQueries(t *testing.T, pid int, address string, questions []load.Question) time.Duration {
	t.Helper()
	before := cpuTime(t, pid)
	r, err := load.AtOnce(t.Context(), address, questions, comparedQueries, flatOutOpen)
	if err != nil || r.Answered() != r.Asked {
		t.Fatalf("not every question was answered: %v, %s", err, r)
	}
	return cpuTime(t, pid) - before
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
