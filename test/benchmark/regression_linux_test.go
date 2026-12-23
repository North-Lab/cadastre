package benchmark

import (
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

	var queries, simpleQueries costs
	var changes []time.Duration
	for range comparedRounds {
		queries.addQueries(t, n.PID(), n.DNSAddresses[0], n.questions)
		simpleQueries.addQueries(t, r.pid(), r.address, r.questions)
		changes = append(changes, n.costOfChanges())
	}
	requireCost(t, "CPU time for queries", median(queries.cpu), median(simpleQueries.cpu), queryLimit)
	requireCost(t, "Time for queries", median(queries.elapsed), median(simpleQueries.elapsed), queryTimeLimit)
	requireCost(t, "CPU time for changes", median(changes), median(simpleQueries.cpu), changeLimit)
}

// costs has one of each for every round.
type costs struct{ cpu, elapsed []time.Duration }

func median(all []time.Duration) time.Duration {
	return slices.Sorted(slices.Values(all))[len(all)/2]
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

func (c *costs) addQueries(t *testing.T, pid int, address string, questions []load.Question) {
	t.Helper()
	before := cpuTime(t, pid)
	r, err := load.AtOnce(t.Context(), address, questions, comparedQueries, flatOutOpen)
	if err != nil || r.Answered() != r.Asked {
		t.Fatalf("not every question was answered: %v, %s", err, r)
	}
	c.cpu, c.elapsed = append(c.cpu, cpuTime(t, pid)-before), append(c.elapsed, r.Elapsed)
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
