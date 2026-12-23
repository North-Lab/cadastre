package test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func TestSplitNetworkLosesNoAcknowledgedChange(t *testing.T) {
	t.Parallel()
	for _, leads := range []bool{true, false} {
		t.Run(fmt.Sprintf("leads=%v", leads), func(t *testing.T) {
			t.Parallel()
			network := harness.NewNetwork(t)
			nodes := harness.StartClusterOf(t, network.NewConfig(t, "node-1"), network.NewConfig(t, "node-2"), network.NewConfig(t, "node-3"))
			zone, token := createEverywhere(t, nodes)
			reader := createToken(t, nodes[0], "reader", "read-only", inAnHour())
			waitForSame(t, nodes, func(n *harness.Node) any { tokens, _ := listTokens(t, n); return tokens })
			alone, others := pickNode(t, nodes, leads)
			id := status(t, alone).NodeId
			changes := startTraffic(t, zone.Id, token.Value, "during", nodes...)
			changes.waitForMore(t, 10)

			network.CutOff(t, id)
			harness.Eventually(t, func() error {
				if s := status(t, alone); s.Quorum {
					return fmt.Errorf("the status of the node that is cut off is %+v", s)
				}
				return nil
			})
			changes.waitForMore(t, 10)
			www := recordSet("www.home.example", "A", 60, "192.0.2.2")
			var changed bool
			for _, set := range listRecordSets(t, others[0], zone.Id) {
				if set.Name == www.Name {
					requireStatus(t, "a change on the larger side", http.StatusOK, "")(others[0].AdminClient().ReplaceRecordSetWithResponse(t.Context(), zone.Id, set.Id, www))
					changed = true
				}
			}
			if !changed {
				t.Fatal("the larger side has no www.home.example")
			}
			requireStatus(t, "revoking a token on the larger side", http.StatusNoContent, "")(others[0].AdminClient().DeleteApiTokenWithResponse(t.Context(), reader.Id))
			requireAddress(t, "on the larger side", others[0], "www.home.example", "192.0.2.2")

			requireAddress(t, "cut off", alone, "www.home.example", "192.0.2.1")
			alone.RequireLogged("this node has no quorum")
			asked := time.Now()
			api := alone.Client(harness.WithToken(token.Value))
			requireStatus(t, "removing a node through the one that is cut off", http.StatusServiceUnavailable, "it has no quorum and takes no changes")(
				api.RemoveNodeWithResponse(t.Context(), status(t, others[0]).NodeId))
			requireStatus(t, "a DNS name on the node that is cut off", http.StatusServiceUnavailable, "it has no quorum and takes no changes")(
				api.CreateRecordSetWithResponse(t.Context(), zone.Id, recordSet("alone.home.example", "A", 60, "192.0.2.5")))
			// Asking the others first would take 3 seconds for each of them.
			if took := time.Since(asked); took > 3*time.Second {
				t.Errorf("a node that is cut off takes %s to refuse", took)
			}
			requireStatus(t, "a change on the node that is cut off", http.StatusServiceUnavailable, "it has no quorum and takes no changes")(
				alone.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "alone.example"}))
			// It cannot know that the token was revoked (ADR 0023).
			requireStatus(t, "reading with a revoked token on the node that is cut off", http.StatusOK, "")(
				alone.Client(harness.WithToken(reader.Value)).ListZonesWithResponse(t.Context()))

			network.Reconnect(t, id)
			harness.Eventually(t, func() error {
				response, err := alone.Client(harness.WithToken(reader.Value)).ListZonesWithResponse(t.Context())
				if err != nil || response.StatusCode() != http.StatusUnauthorized {
					return fmt.Errorf("after the split, the revoked token gives %+v, %v", response, err)
				}
				return nil
			})
			changes.waitForMore(t, 10)
			acknowledged := changes.end()
			requireSameState(t, nodes, zone.Id)
			requireHeld(t, alone, zone.Id, acknowledged)
			requireAddress(t, "after the split", alone, "www.home.example", "192.0.2.2")
			createZone(t, alone, client.ZoneSettings{Name: "together.example"})
		})
	}
}

const (
	diskSize   = 48
	diskIsFull = "the disk with data_dir has less than 16 MiB free"
)

func TestFullDiskStopsChangesOnlyOnItsNode(t *testing.T) {
	t.Parallel()
	for _, leads := range []bool{true, false} {
		t.Run(fmt.Sprintf("leads=%v", leads), func(t *testing.T) {
			t.Parallel()
			var configs []*harness.Config
			for i := range 3 {
				config := harness.NewClusterConfig(t, fmt.Sprintf("node-%d", i+1))
				harness.SmallDisk(t, config, diskSize)
				configs = append(configs, config)
			}
			nodes := harness.StartClusterOf(t, configs...)
			zone, token := createEverywhere(t, nodes)
			full, others := pickNode(t, nodes, leads)

			full.Config.FillDisk(t)
			requireStatus(t, "a change on the node with the full disk", http.StatusServiceUnavailable, diskIsFull)(
				full.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "full.example"}))
			for i, node := range others {
				createRecordSet(t, node, zone.Id, recordSet(fmt.Sprintf("other-%d.home.example", i), "A", 60, "192.0.2.3"))
			}
			requireAddress(t, "with a full disk", full, "www.home.example", "192.0.2.1")
			// Neither a clean start nor one after a crash needs more room.
			full.Restart()
			requireAddress(t, "after a restart with a full disk", full, "www.home.example", "192.0.2.1")
			full.Kill()
			full.StartAgain()
			requireAddress(t, "after a crash with a full disk", full, "www.home.example", "192.0.2.1")
			changes := startTraffic(t, zone.Id, token.Value, "during", others...)
			changes.waitForMore(t, 10)

			full.Config.EmptyDisk(t)
			changes.waitForMore(t, 10)
			acknowledged := changes.end()
			requireSameState(t, nodes, zone.Id)
			requireHeld(t, full, zone.Id, acknowledged)
			createZone(t, full, client.ZoneSettings{Name: "room.example"})
		})
	}
}

// A follower with a full disk still answers the leader, which so keeps its place.
func TestFollowerWithAFullDiskDoesNotCountForTheQuorum(t *testing.T) {
	t.Parallel()
	configs := []*harness.Config{harness.NewClusterConfig(t, "node-1"), harness.NewClusterConfig(t, "node-2"), harness.NewClusterConfig(t, "node-3")}
	for _, config := range configs {
		harness.SmallDisk(t, config, diskSize)
	}
	nodes := harness.StartClusterOf(t, configs...)
	createEverywhere(t, nodes)
	leader, others := leaderOf(t, nodes)
	full, healthy := others[0], others[1]
	full.Config.FillDisk(t)
	requireStatus(t, "removing the only other node with room", http.StatusConflict, "have room on their disk")(
		leader.AdminClient().RemoveNodeWithResponse(t.Context(), status(t, healthy).NodeId))

	healthy.Kill()
	create := func(name string) (*client.CreateZoneResponse, error) {
		return leader.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: name})
	}
	requireStatus(t, "a change that nobody else can take", http.StatusServiceUnavailable, "may have been made or not")(create("first.example"))
	requireStatus(t, "the change after it", http.StatusServiceUnavailable, "too few nodes take changes")(create("second.example"))
	if s := status(t, leader); s.Quorum {
		t.Errorf("the status is %+v", s)
	}
	requireMetrics(t, leader, map[string]float64{"cadastre_node_has_quorum": 0, "cadastre_raft_has_leader": 1})
	leader.RequireLogged("this node has no quorum")
	requireAddress(t, "without a quorum", leader, "www.home.example", "192.0.2.1")

	full.Config.EmptyDisk(t)
	harness.Eventually(t, func() error {
		if s := status(t, leader); !s.Quorum {
			return fmt.Errorf("with room again, the status is %+v", s)
		}
		return nil
	})
	created, err := create("third.example")
	requireStatus(t, "a change with room again", http.StatusCreated, "")(created, err)
	leader.RequireLogged("this node has a quorum again")
	requireMetrics(t, leader, map[string]float64{"cadastre_node_has_quorum": 1})
	both := []*harness.Node{leader, full}
	waitForSame(t, both, func(n *harness.Node) any { return listZones(t, n) })
	var names []string
	for _, zone := range listZones(t, full) {
		names = append(names, zone.Name)
	}
	slices.Sort(names)
	// The leader kept the first change in its log, and refused the second.
	if want := []string{"first.example", "home.example", "third.example"}; !slices.Equal(names, want) {
		t.Errorf("the zones are %q, want %q", names, want)
	}
}

func TestFirstStartWithAFullDiskCanBeRepeated(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	harness.SmallDisk(t, config, diskSize)
	// The database itself still fits.
	config.FillDiskTo(t, 4)
	if result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t)); result.Code != 1 || !strings.Contains(result.Stderr, diskIsFull) {
		t.Fatalf("with a full disk, the node exited with %d: %s", result.Code, result.Stderr)
	}
	config.EmptyDisk(t)
	createZone(t, harness.Start(t, config), client.ZoneSettings{Name: "home.example"})
}

func TestFullDiskOfASingleNodeKeepsItsAnswers(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	harness.SmallDisk(t, config, diskSize)
	node := harness.Start(t, config)
	zone, _ := createEverywhere(t, []*harness.Node{node})
	node.Config.FillDisk(t)
	refused := func() {
		t.Helper()
		requireStatus(t, "a change with a full disk", http.StatusServiceUnavailable, diskIsFull)(
			node.AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "full.example"}))
		requireAddress(t, "with a full disk", node, "www.home.example", "192.0.2.1")
		harness.Eventually(t, func() error {
			if s := status(t, node); s.Quorum {
				return fmt.Errorf("with a full disk, the status is %+v", s)
			}
			return nil
		})
		requireMetrics(t, node, map[string]float64{"cadastre_node_has_quorum": 0})
	}
	refused()
	node.Kill()
	node.StartAgain()
	refused()
	node.Config.EmptyDisk(t)
	harness.Eventually(t, func() error {
		if s := status(t, node); !s.Quorum {
			return fmt.Errorf("with room again, the status is %+v", s)
		}
		return nil
	})
	createRecordSet(t, node, zone.Id, recordSet("room.home.example", "A", 60, "192.0.2.4"))
}
