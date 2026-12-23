package test

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// failoverTime is what "within seconds" may take on a busy machine.
const failoverTime = 15 * time.Second

// traffic changes a zone all the time, through one node after another.
type traffic struct {
	stop    chan struct{}
	stopped sync.WaitGroup

	mu           sync.Mutex
	acknowledged map[string]bool
	// refused has the reason of each change that a node did not acknowledge.
	refused []string
}

// startTraffic needs a token that every one of the nodes has already.
func startTraffic(t *testing.T, zoneID, token, prefix string, nodes ...*harness.Node) *traffic {
	t.Helper()
	r := &traffic{stop: make(chan struct{}), acknowledged: map[string]bool{}}
	for i, node := range nodes {
		// A node can start again at another address, so each has a client from now.
		api := node.Client(harness.WithToken(token))
		r.stopped.Go(func() {
			for j := 0; ; j++ {
				select {
				case <-r.stop:
					return
				default:
				}
				name := fmt.Sprintf("%s-%d-%d.home.example", prefix, i, j)
				response, err := api.CreateRecordSetWithResponse(t.Context(), zoneID, recordSet(name, "A", 60, "192.0.2.7"))
				if err != nil || response.JSON201 == nil {
					reason := fmt.Sprint(err)
					if err == nil {
						reason = response.Status() + ": " + string(response.Body)
					}
					r.mu.Lock()
					r.refused = append(r.refused, name+": "+reason)
					r.mu.Unlock()
					// The node can be dead, and must not be asked in a tight loop.
					time.Sleep(20 * time.Millisecond)
					continue
				}
				r.mu.Lock()
				r.acknowledged[name] = true
				r.mu.Unlock()
			}
		})
	}
	t.Cleanup(func() { r.end() })
	return r
}

func (r *traffic) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.acknowledged)
}

// waitForMore returns once more changes were acknowledged.
func (r *traffic) waitForMore(t *testing.T, more int) {
	t.Helper()
	want := r.count() + more
	harness.Eventually(t, func() error {
		if got := r.count(); got < want {
			return fmt.Errorf("%d changes were acknowledged, want %d", got, want)
		}
		return nil
	})
}

// end returns the names of all changes that were acknowledged.
func (r *traffic) end() []string {
	select {
	case <-r.stop:
	default:
		close(r.stop)
	}
	r.stopped.Wait()
	return slices.Sorted(maps.Keys(r.acknowledged))
}

func requireHeld(t *testing.T, node *harness.Node, zoneID string, names []string) {
	t.Helper()
	held := map[string]bool{}
	for _, set := range listRecordSets(t, node, zoneID) {
		held[set.Name] = true
	}
	var lost []string
	for _, name := range names {
		if !held[name] {
			lost = append(lost, name)
		}
	}
	if len(lost) > 0 {
		t.Errorf("%s lost %d of %d acknowledged changes: %q", status(t, node).NodeId, len(lost), len(names), lost)
	}
}

func requireSameState(t *testing.T, nodes []*harness.Node, zoneID string) {
	t.Helper()
	waitForSame(t, nodes, func(n *harness.Node) any { return listRecordSets(t, n, zoneID) })
	waitForSame(t, nodes, func(n *harness.Node) any { return serial(t, n, zoneID) })
	waitForSame(t, nodes, func(n *harness.Node) any { return auditHistory(t, n, client.ListAuditHistoryParams{}) })
}

func leaderOf(t *testing.T, nodes []*harness.Node) (leader *harness.Node, others []*harness.Node) {
	t.Helper()
	for _, node := range nodes {
		if s := status(t, node); s.LeaderId != nil && *s.LeaderId == s.NodeId {
			leader = node
		} else {
			others = append(others, node)
		}
	}
	if leader == nil {
		t.Fatal("no node leads the cluster")
	}
	return leader, others
}

// pickNode returns the leader if leads is set, and otherwise a node that follows it.
func pickNode(t *testing.T, nodes []*harness.Node, leads bool) (picked *harness.Node, others []*harness.Node) {
	t.Helper()
	leader, followers := leaderOf(t, nodes)
	if leads {
		return leader, followers
	}
	return followers[0], append([]*harness.Node{leader}, followers[1:]...)
}

func createEverywhere(t *testing.T, nodes []*harness.Node) (zone client.Zone, token client.CreatedAPIToken) {
	t.Helper()
	zone = createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, nodes[0], zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	token = createToken(t, nodes[0], "tool", "admin", inAnHour())
	waitForSame(t, nodes, func(n *harness.Node) any { tokens, _ := listTokens(t, n); return tokens })
	return zone, token
}

func requireAddress(t *testing.T, when string, node *harness.Node, name, address string) {
	t.Helper()
	if got := resolve(t, node, name+"."); len(got) != 1 || !strings.Contains(got[0], address) {
		t.Errorf("%s, %s has the answer %q, want %s", when, name, got, address)
	}
}

// eventuallyCreatesZone waits until the node takes changes after another one died.
func eventuallyCreatesZone(t *testing.T, node *harness.Node, name string) {
	t.Helper()
	harness.Eventually(t, func() error {
		response, err := node.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: name})
		if err != nil {
			return err
		}
		switch response.StatusCode() {
		// A conflict means that an earlier attempt worked although its answer was lost.
		case http.StatusCreated, http.StatusConflict:
			return nil
		}
		return fmt.Errorf("after a node died, a change gives %s: %s", response.Status(), response.Body)
	})
}

func TestAnyNodeCanDie(t *testing.T) {
	t.Parallel()
	for _, leads := range []bool{true, false} {
		t.Run(fmt.Sprintf("leads=%v", leads), func(t *testing.T) {
			t.Parallel()
			nodes := harness.StartCluster(t, 3)
			zone, token := createEverywhere(t, nodes)
			victim, others := pickNode(t, nodes, leads)
			changes := startTraffic(t, zone.Id, token.Value, "during", nodes...)
			changes.waitForMore(t, 10)

			victim.Kill()
			killed := time.Now()
			for i, node := range others {
				requireAddress(t, "right after a node died", node, "www.home.example", "192.0.2.1")
				eventuallyCreatesZone(t, node, fmt.Sprintf("after-%d.example", i))
				requireAddress(t, "after a change", node, "www.home.example", "192.0.2.1")
			}
			if took := time.Since(killed); took > failoverTime {
				t.Errorf("changes worked again after %s", took)
			}
			changes.waitForMore(t, 10)

			// It was killed while it was writing.
			victim.StartAgain()
			changes.waitForMore(t, 10)
			acknowledged := changes.end()
			requireSameState(t, nodes, zone.Id)
			requireHeld(t, victim, zone.Id, acknowledged)
			requireStatus(t, "a change through the node that came back", http.StatusCreated, "")(
				victim.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "back.example"}))
		})
	}
}

func TestNodeKilledWhileWritingStartsWithEveryAcknowledgedChange(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone, token := createEverywhere(t, []*harness.Node{node})
	var acknowledged []string
	for round := range 5 {
		// The same node several times gives changes at the same time.
		changes := startTraffic(t, zone.Id, token.Value, fmt.Sprintf("round-%d", round), node, node, node, node)
		changes.waitForMore(t, 10+7*round)
		node.Kill()
		acknowledged = append(acknowledged, changes.end()...)
		node.StartAgain()
		requireHeld(t, node, zone.Id, acknowledged)
	}
}

func TestDeadNodeIsReplacedWhileTheClusterRuns(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 3)
	zone, token := createEverywhere(t, nodes)
	dead, others := leaderOf(t, nodes)
	id := status(t, dead).NodeId
	changes := startTraffic(t, zone.Id, token.Value, "during", others...)
	dead.Kill()
	changes.waitForMore(t, 10)
	requireStatus(t, "removing the dead node", http.StatusNoContent, "")(others[0].AdminClient().RemoveNodeWithResponse(t.Context(), id))

	// One has the name of the node that died, and one another.
	for _, id := range []string{id, "node-4"} {
		changes.waitForMore(t, 10)
		others = append(others, harness.StartJoined(t, harness.NewClusterConfig(t, id), others[0]))
	}
	changes.waitForMore(t, 10)
	acknowledged := changes.end()
	requireSameState(t, others, zone.Id)
	for _, node := range others {
		requireHeld(t, node, zone.Id, acknowledged)
	}
	waitForSame(t, others, func(n *harness.Node) any { return listNodes(t, n) })
	for _, node := range listNodes(t, others[0]) {
		if node.State != client.Active {
			t.Errorf("the new cluster has the node %+v", node)
		}
	}
	// The new ones count, so another one can die.
	others[0].Kill()
	eventuallyCreatesZone(t, others[2], "again.example")
}

func TestNodeWithoutQuorumAnswersFromItsLastKnownStateAfterARestart(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 3)
	zone, token := createEverywhere(t, nodes)
	alone := follower(t, nodes)
	for _, node := range nodes {
		if s := status(t, node); !s.Quorum {
			t.Errorf("with all nodes, the status is %+v", s)
		}
	}
	// Nothing follows this change that could tell the node later that it is committed.
	createRecordSet(t, alone, zone.Id, recordSet("last.home.example", "A", 60, "192.0.2.9"))
	for _, node := range nodes {
		node.Kill()
	}

	alone.StartAgain()
	requireAlone := func(when string) {
		t.Helper()
		requireAddress(t, when, alone, "www.home.example", "192.0.2.1")
		requireAddress(t, when, alone, "last.home.example", "192.0.2.9")
		if s := status(t, alone); s.Quorum || s.LeaderId != nil || len(s.Nodes) != 3 {
			t.Errorf("%s, the status is %+v", when, s)
		}
		api := alone.Client(harness.WithToken(token.Value))
		requireStatus(t, when+", reading with a token", http.StatusOK, "last.home.example")(api.ListRecordSetsWithResponse(t.Context(), zone.Id))
		requireStatus(t, when+", a change", http.StatusServiceUnavailable, "it has no quorum and takes no changes")(
			api.CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "alone.example"}))
	}
	requireAlone("alone")
	alone.RequireLogged("this node has no quorum")
	alone.Restart()
	requireAlone("after a second start")

	for _, node := range nodes {
		if node != alone {
			node.StartUnready()
		}
	}
	harness.Eventually(t, func() error {
		if s := status(t, alone); !s.Quorum {
			return fmt.Errorf("with the others back, the status is %+v", s)
		}
		return nil
	})
	createZone(t, alone, client.ZoneSettings{Name: "together.example"})
	alone.RequireLogged("this node has a quorum again")
	if got := listZones(t, alone); len(got) != 2 || !reflect.DeepEqual(got[0].Name, "home.example") {
		t.Errorf("the zones are %+v", got)
	}
}
