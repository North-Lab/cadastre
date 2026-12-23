package test

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/harness"
)

func listNodes(t *testing.T, node *harness.Node) []client.Node {
	t.Helper()
	response, err := node.AdminClient().ListNodesWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing nodes answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.Nodes
}

func follower(t *testing.T, nodes []*harness.Node) *harness.Node {
	t.Helper()
	for _, node := range nodes {
		if s := status(t, node); s.LeaderId != nil && *s.LeaderId != s.NodeId {
			return node
		}
	}
	t.Fatal("no node follows another")
	return nil
}

func TestThreeNodesGiveTheSameAnswers(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	zone := createZone(t, first, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, first, zone.Id, recordSet("before.home.example", "A", 60, "192.0.2.100"))
	nodes := []*harness.Node{first}
	for _, id := range []string{"node-2", "node-3"} {
		node := harness.StartJoined(t, harness.NewClusterConfig(t, id), nodes[len(nodes)-1])
		if got := resolve(t, node, "before.home.example."); len(got) != 1 {
			t.Errorf("%s was ready and answered %q for a name from before it joined", id, got)
		}
		nodes = append(nodes, node)
	}

	// Each node takes a change, and has it when the call returns.
	for i, node := range nodes {
		name := fmt.Sprintf("n%d.home.example", i)
		createRecordSet(t, node, zone.Id, recordSet(name, "A", 60, fmt.Sprintf("192.0.2.%d", i+1)))
		if got := resolve(t, node, name+"."); len(got) != 1 {
			t.Errorf("node %d answered %q for the name that it had just taken", i+1, got)
		}
	}
	_, tool := createUpdateKey(t, nodes[1], client.NewUpdateKey{Name: "tool", Zones: []string{"home.example"}})
	for i, node := range nodes {
		name := fmt.Sprintf("u%d.home.example.", i)
		waitForSame(t, nodes, func(n *harness.Node) any { keys, _ := listUpdateKeys(t, n); return keys })
		tool.update(t, node, "an update to "+name, updateOf("home.example.", addA(name, byte(50+i))), codeSuccess)
		if got := resolve(t, node, name); len(got) != 1 {
			t.Errorf("node %d answered %q for the name of the update that it had just taken", i+1, got)
		}
	}

	waitForSame(t, nodes, func(n *harness.Node) any { return listRecordSets(t, n, zone.Id) })
	waitForSame(t, nodes, func(n *harness.Node) any { return serial(t, n, zone.Id) })
	waitForSame(t, nodes, func(n *harness.Node) any {
		return show(ask(t, n, "udp", question{name: "home.example.", recordType: dnsmessage.TypeSOA}).Answers)
	})
	waitForSame(t, nodes, func(n *harness.Node) any { return auditHistory(t, n, client.ListAuditHistoryParams{}) })
	if sets := listRecordSets(t, nodes[2], zone.Id); len(sets) != 7 {
		t.Errorf("the cluster has %d record sets, want 7", len(sets))
	}
	waitForSame(t, nodes, func(n *harness.Node) any { return listNodes(t, n) })
	want := []client.Node{}
	for i, node := range nodes {
		want = append(want, client.Node{Id: fmt.Sprintf("node-%d", i+1), Address: &node.ClusterAddress, State: client.Active})
	}
	got := listNodes(t, first)
	for i := range got {
		if deref(got[i].Version) == "" || deref(got[i].ReadsFormat) != formats.Newest {
			t.Errorf("%s has the version %q and reads format %d", got[i].Id, deref(got[i].Version), deref(got[i].ReadsFormat))
		}
		got[i].Version, got[i].ReadsFormat = nil, nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the nodes are %+v, want %+v", got, want)
	}

	// It may come back at another address.
	nodes[1].Config.Set("cluster.address", "127.0.0.1:0")
	nodes[1].Restart()
	if got := listNodes(t, nodes[1]); deref(got[1].Address) != nodes[1].ClusterAddress || got[1].State != client.Active {
		t.Errorf("after a move of node 2 the nodes are %+v", got)
	}
	if got := resolve(t, nodes[1], "n2.home.example."); len(got) != 1 {
		t.Errorf("a node that restarted answered %q", got)
	}
}

func TestThreeNodesGiveTheSameTransfer(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 3)
	zone := createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	reverse := createZone(t, nodes[0], client.ZoneSettings{Name: "2.0.192.in-addr.arpa"})
	_, key := createUpdateKey(t, nodes[1], client.NewUpdateKey{Name: "tool", Zones: []string{zone.Name, reverse.Name}, ZoneTransfers: new(true)})
	waitForSame(t, nodes, func(n *harness.Node) any { keys, _ := listUpdateKeys(t, n); return keys })

	want := createLargeZone(t, nodes[2], zone.Id)
	var wantReverse []string
	for i, node := range nodes {
		set := recordSet(fmt.Sprintf("a%d.home.example", i), "A", 60, fmt.Sprintf("192.0.2.%d", 20-i), "192.0.2.30")
		set.ReverseRecords = new(true)
		createRecordSet(t, node, zone.Id, set)
		name := fmt.Sprintf("u%d.home.example.", i)
		key.update(t, node, "an update to "+name, updateOf("home.example.", addA(name, byte(50+i))), codeSuccess)
		want = append(want,
			fmt.Sprintf("a%d.home.example. 60 A 192.0.2.%d", i, 20-i), fmt.Sprintf("a%d.home.example. 60 A 192.0.2.30", i),
			fmt.Sprintf("%s 300 A 192.0.2.%d", name, 50+i))
		wantReverse = append(wantReverse,
			fmt.Sprintf("%d.2.0.192.in-addr.arpa. 60 PTR a%d.home.example.", 20-i, i), fmt.Sprintf("30.2.0.192.in-addr.arpa. 60 PTR a%d.home.example.", i))
	}

	requireSame := func(when string) {
		t.Helper()
		for name, records := range map[string][]string{zone.Name: want, reverse.Name: wantReverse} {
			// It compares the serial number and each record in its place.
			transfer := func(n *harness.Node) any { return key.transfer(t, n, transferRequest(name, dnsmessage.TypeAXFR)) }
			waitForSame(t, nodes, transfer)
			requireRecords(t, name+" "+when, transfer(nodes[0]).(transferred), records...)
		}
	}
	requireSame("after changes on every node")
	nodes[2].Restart()
	requireSame("after a restart")
}

// waitForSame waits for the followers, which can hear of a change after the call
// that made it on another node.
func waitForSame(t *testing.T, nodes []*harness.Node, read func(*harness.Node) any) {
	t.Helper()
	harness.Eventually(t, func() error {
		want := read(nodes[0])
		for i, node := range nodes[1:] {
			if got := read(node); !reflect.DeepEqual(got, want) {
				return fmt.Errorf("node %d has %+v\nnode 1 has %+v", i+2, got, want)
			}
		}
		return nil
	})
}

func TestRefusedChangeOnAFollowerSaysWhy(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 2)
	zone := createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	node := follower(t, nodes)
	createZone(t, node, client.ZoneSettings{Name: "other.example"})
	response, err := writer(t, node, "tool").DeleteZoneWithResponse(t.Context(), zone.Id, nil)
	requireStatus(t, "deleting another's zone on a follower", http.StatusConflict, "belongs to the emergency admin")(response, err)
}

func TestConcurrentChangesOnAFollowerEachGetTheirOwnResult(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 2)
	zone := createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	node := follower(t, nodes)
	admin, tool := node.AdminClient(), writer(t, node, "tool")
	var changes sync.WaitGroup
	for i := range 10 {
		changes.Go(func() {
			name := fmt.Sprintf("zone-%d.example", i)
			created, err := admin.CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: name})
			if err != nil || created.JSON201 == nil || created.JSON201.Name != name {
				t.Errorf("creating %s gives %+v, %v", name, created, err)
			}
		})
		changes.Go(func() {
			refused, err := tool.DeleteZoneWithResponse(t.Context(), zone.Id, nil)
			if err != nil || refused.StatusCode() != http.StatusConflict || !strings.Contains(string(refused.Body), "belongs to the emergency admin") {
				t.Errorf("deleting another's zone gives %+v, %v", refused, err)
			}
		})
	}
	changes.Wait()
	if got := listZones(t, node); len(got) != 11 {
		t.Errorf("the follower has %d zones, want 11", len(got))
	}
}

func TestJoinTokenIsShortLivedAndListedWhileItWorks(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	create := func(minutes *int32, want time.Duration) client.CreatedJoinToken {
		t.Helper()
		before := time.Now()
		response, err := node.AdminClient().CreateJoinTokenWithResponse(t.Context(), client.JoinTokenSettings{ValidMinutes: minutes})
		requireStatus(t, "creating a join token", http.StatusCreated, "")(response, err)
		if response.JSON201 == nil {
			t.FailNow()
		}
		// The node leaves out the fraction of a second.
		if at := response.JSON201.ExpiresAt; at.Before(before.Add(want-time.Second)) || at.After(time.Now().Add(want)) {
			t.Errorf("a token made at %s expires at %s, want %s later", before, at, want)
		}
		return *response.JSON201
	}
	requireListed := func(when string, want ...client.CreatedJoinToken) {
		t.Helper()
		response, err := node.AdminClient().ListJoinTokensWithResponse(t.Context())
		requireStatus(t, "listing join tokens", http.StatusOK, "")(response, err)
		listed := map[string]time.Time{}
		for _, token := range response.JSON200.JoinTokens {
			listed[token.Id] = token.ExpiresAt
		}
		wanted := map[string]time.Time{}
		for _, token := range want {
			wanted[token.Id] = token.ExpiresAt
			if strings.Contains(string(response.Body), token.Value) {
				t.Errorf("%s, the list has the value of a token", when)
			}
		}
		if !reflect.DeepEqual(listed, wanted) {
			t.Errorf("%s, the list has %v, want %v", when, listed, wanted)
		}
	}
	used, deleted := create(nil, time.Hour), create(new(int32(5)), 5*time.Minute)
	for _, minutes := range []int32{-1, 1441} {
		response, err := node.AdminClient().CreateJoinTokenWithResponse(t.Context(), client.JoinTokenSettings{ValidMinutes: &minutes})
		requireStatus(t, fmt.Sprintf("a token for %d minutes", minutes), http.StatusUnprocessableEntity, "valid_minutes")(response, err)
	}
	requireListed("before any is used", used, deleted)
	if result := harness.RunJoin(t, harness.NewClusterConfig(t, "node-2"), node, used.Value); result.Code != 0 {
		t.Fatalf("joining exited with %d: %s", result.Code, result.Stderr)
	}
	requireListed("after one was used", deleted)
	response, err := node.AdminClient().DeleteJoinTokenWithResponse(t.Context(), deleted.Id)
	requireStatus(t, "deleting a join token", http.StatusNoContent, "")(response, err)
	requireListed("after the other was deleted")
}

func TestJoinTokenLetsOneNodeIn(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	refused := func(what string, config *harness.Config, token, reason string) {
		t.Helper()
		result := harness.RunJoin(t, config, first, token)
		if result.Code != 1 || !strings.Contains(result.Stderr, reason) {
			t.Errorf("%s: exit code %d, %q, want %q", what, result.Code, result.Stderr, reason)
		}
		if strings.Contains(result.Stderr, token) && token != "" {
			t.Errorf("%s: the message has the token", what)
		}
	}
	token := first.NewJoinToken()

	otherKey := harness.NewClusterConfig(t, "node-2")
	otherKey.WriteFile(t, "encryption.key", testSecret(9))
	refused("another encryption key", otherKey, token.Value, "the encryption key of the new node is not that of the cluster")
	refused("no token", harness.NewClusterConfig(t, "node-2"), "", "this is not a join token")
	refused("the ID of another node", harness.NewClusterConfig(t, "node-1"), token.Value, "already has a node")
	stranger := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	refused("the token of another cluster", harness.NewClusterConfig(t, "node-2"), stranger.NewJoinToken().Value, "not of the cluster that the join token is for")

	// None of those used the token up.
	if result := harness.RunJoin(t, harness.NewClusterConfig(t, "node-2"), first, token.Value); result.Code != 0 {
		t.Fatalf("joining exited with %d: %s", result.Code, result.Stderr)
	}
	refused("a used token", harness.NewClusterConfig(t, "node-3"), token.Value, "is unknown, was used or has expired")
	nodes := listNodes(t, first)
	if len(nodes) != 2 || nodes[1].State != client.Joined || nodes[1].Address != nil {
		t.Errorf("before the new node starts, the nodes are %+v", nodes)
	}

	deleted := first.NewJoinToken()
	response, err := first.AdminClient().DeleteJoinTokenWithResponse(t.Context(), deleted.Id)
	requireStatus(t, "deleting a join token", http.StatusNoContent, "")(response, err)
	refused("a deleted token", harness.NewClusterConfig(t, "node-3"), deleted.Value, "is unknown, was used or has expired")

	history := auditHistory(t, first, client.ListAuditHistoryParams{})
	var joined *client.AuditEntry
	for _, entry := range history.Entries {
		if entry.Action == "join-node" && entry.Object.Kind == "node" {
			joined = &entry
		}
	}
	if joined == nil || joined.Route != "join" || joined.Writer.Kind != "join-token" || joined.Writer.Name != token.Id || deref(joined.Object.Id) != "node-2" {
		t.Errorf("the entry of the new node is %+v", joined)
	}
}

func TestNodeCannotJoinWithAUsedDataDirectory(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	config := harness.NewClusterConfig(t, "node-2")
	harness.Start(t, config).Stop()
	if result := harness.RunJoin(t, config, first, first.NewJoinToken().Value); result.Code != 1 || !strings.Contains(result.Stderr, "already holds a node") {
		t.Errorf("exit code %d: %s", result.Code, result.Stderr)
	}
}

// removedFromCluster is the exit code that keeps a service manager from starting the node again.
const removedFromCluster = 4

func TestRemovedNodeStopsAndNeedsANewToken(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 3)
	createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	remove := func(what string, through *harness.Node, id string, status int, reason string) {
		t.Helper()
		response, err := through.AdminClient().RemoveNodeWithResponse(t.Context(), id)
		requireStatus(t, what, status, reason)(response, err)
	}
	remove("removing an unknown node", nodes[1], "node-9", http.StatusNotFound, "there is no node")

	// One that is off hears nothing, and finds out when it starts.
	nodes[2].Stop()
	remove("removing a node that is off, through a follower", nodes[1], "node-3", http.StatusNoContent, "")
	result := harness.Run(t, "", "serve", "-bootstrap", nodes[2].Config.Write(t))
	if result.Code != removedFromCluster || !strings.Contains(result.Stderr, "removed from the cluster") {
		t.Errorf("the removed node exited with %d: %s", result.Code, result.Stderr)
	}

	again := harness.NewClusterConfig(t, "node-3")
	third := harness.StartJoined(t, again, nodes[0])
	if got := listZones(t, third); len(got) != 1 {
		t.Errorf("the node that joined again has the zones %+v", got)
	}

	// The leader can be removed too, and through itself.
	leader := *status(t, third).LeaderId
	running := map[string]*harness.Node{"node-1": nodes[0], "node-2": nodes[1], "node-3": third}
	remove("removing the leader", running[leader], leader, http.StatusNoContent, "")
	if code := running[leader].RequireExit(); code != removedFromCluster {
		t.Errorf("the removed leader exited with %d", code)
	}
	delete(running, leader)
	for id, node := range running {
		createZone(t, node, client.ZoneSettings{Name: id + ".example"})
		if got := listNodes(t, node); len(got) != 2 {
			t.Errorf("%s has the nodes %+v", id, got)
		}
	}
}

func TestRunningFollowerStopsWhenAnotherNodeRemovesIt(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 3)
	removed := follower(t, nodes)
	id := status(t, removed).NodeId
	rest := slices.DeleteFunc(slices.Clone(nodes), func(n *harness.Node) bool { return n == removed })
	response, err := rest[0].AdminClient().RemoveNodeWithResponse(t.Context(), id)
	requireStatus(t, "removing a running follower", http.StatusNoContent, "")(response, err)
	if code := removed.RequireExit(); code != removedFromCluster {
		t.Errorf("the removed follower exited with %d", code)
	}
	removed.RequireLogged("this node was removed from the cluster")
	for _, node := range rest {
		createZone(t, node, client.ZoneSettings{Name: status(t, node).NodeId + ".example"})
	}
	waitForSame(t, rest, func(n *harness.Node) any { return listNodes(t, n) })
	if got := listNodes(t, rest[0]); len(got) != 2 {
		t.Errorf("the nodes are %+v", got)
	}
}

func TestLastWorkingNodesCannotBeRemoved(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 1)
	remove := func(node *harness.Node, id, reason string) {
		t.Helper()
		response, err := node.AdminClient().RemoveNodeWithResponse(t.Context(), id)
		requireStatus(t, "removing "+id, http.StatusConflict, reason)(response, err)
	}
	remove(nodes[0], "node-1", "only node")
	nodes = append(nodes, harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), nodes[0]))
	nodes = append(nodes, harness.StartJoined(t, harness.NewClusterConfig(t, "node-3"), nodes[0]))
	nodes[2].Kill()
	remove(nodes[0], "node-2", "too few of the others")
}

func TestNodeThatLosesItsQuorumAnswersAndRefusesChanges(t *testing.T) {
	t.Parallel()
	nodes := harness.StartCluster(t, 2)
	zone := createZone(t, nodes[0], client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, nodes[0], zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	nodes[1].Kill()
	harness.Eventually(t, func() error {
		if s := status(t, nodes[0]); s.Quorum || s.LeaderId != nil || len(s.Nodes) != 2 {
			return fmt.Errorf("status %+v, want two nodes and no leader", s)
		}
		return nil
	})
	requireMetrics(t, nodes[0], map[string]float64{
		"cadastre_node_has_quorum": 0, "cadastre_raft_has_leader": 0, `cadastre_raft_state{state="leader"}`: 0, "cadastre_cluster_nodes": 2,
		"cadastre_node_ready": 1, "cadastre_replicated_state_stopped": 0,
	})
	health, err := nodes[0].Client().GetHealthWithResponse(t.Context())
	requireStatus(t, "health", http.StatusOK, "")(health, err)
	requireAddress(t, "without quorum", nodes[0], "www.home.example", "192.0.2.1")
	response, err := nodes[0].AdminClient().CreateZoneWithResponse(t.Context(), client.ZoneSettings{Name: "new.example"})
	requireStatus(t, "a change without quorum", http.StatusServiceUnavailable, "it has no quorum and takes no changes")(response, err)
}

// A node that has just joined could have half of the zones, so it must not answer from
// what it has.
func TestNodeThatNeverHadTheStateWaitsForIt(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	zone := createZone(t, first, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, first, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	config := harness.NewClusterConfig(t, "node-2")
	host, _, err := net.SplitHostPort(config.Get("cluster.address").(string))
	if err != nil {
		t.Fatal(err)
	}
	// The harness does not wait for the log to tell these. No other test uses this host.
	freeUDP, udpErr := net.ListenPacket("udp", host+":0")
	freeTCP, tcpErr := net.Listen("tcp", host+":0")
	if err := errors.Join(udpErr, tcpErr); err != nil {
		t.Fatal(err)
	}
	dns, metrics := freeUDP.LocalAddr().String(), freeTCP.Addr().String()
	freeUDP.Close()
	freeTCP.Close()
	config.Set("dns.listen", []string{dns})
	config.Set("metrics.listen", []string{metrics})
	if result := harness.RunJoin(t, config, first, first.NewJoinToken().Value); result.Code != 0 {
		t.Fatalf("joining exited with %d: %s", result.Code, result.Stderr)
	}
	first.Kill()

	node := harness.StartUnready(t, config)
	// Any other node would answer from its last known state now.
	node.RequireLogged("this node has no quorum")
	health, err := node.Client().GetHealthWithResponse(t.Context())
	requireStatus(t, "health", http.StatusOK, "")(health, err)
	if s := status(t, node); s.NodeId != "node-2" || s.Quorum || s.LeaderId != nil {
		t.Errorf("the status is %+v", s)
	}
	node.MetricsAddresses = []string{metrics}
	requireMetrics(t, node, map[string]float64{"cadastre_node_ready": 0, "cadastre_node_has_quorum": 0, "cadastre_raft_has_leader": 0})
	zones, err := node.AdminClient().ListZonesWithResponse(t.Context())
	requireStatus(t, "zones", http.StatusServiceUnavailable, "still loading its state")(zones, err)
	unchecked, err := node.Client(harness.WithToken("x")).GetStatusWithResponse(t.Context())
	requireStatus(t, "a token", http.StatusServiceUnavailable, "the node cannot check API tokens now")(unchecked, err)
	early, err := net.Dial("udp", dns)
	if err != nil {
		t.Fatal(err)
	}
	defer early.Close()
	if _, err := early.Write(question{name: "www.home.example.", recordType: dnsmessage.TypeA}.pack(t)); err != nil {
		t.Fatal(err)
	}
	early.SetReadDeadline(time.Now().Add(time.Second))
	if size, err := early.Read(make([]byte, 512)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("it answers DNS with %d bytes and the error %v", size, err)
	}

	first.StartAgain()
	node.RequireLogged("node ready")
	node.DNSAddresses = []string{dns}
	requireAddress(t, "once it has the state", node, "www.home.example", "192.0.2.1")
}

func TestJoinedNodeCanBeRemovedAndJoinAgain(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	if result := harness.RunJoin(t, harness.NewClusterConfig(t, "node-2"), first, first.NewJoinToken().Value); result.Code != 0 {
		t.Fatalf("joining exited with %d: %s", result.Code, result.Stderr)
	}
	if got := listNodes(t, first); len(got) != 2 || got[1].State != client.Joined {
		t.Fatalf("before the new node starts, the nodes are %+v", got)
	}
	response, err := first.AdminClient().RemoveNodeWithResponse(t.Context(), "node-2")
	requireStatus(t, "removing it", http.StatusNoContent, "")(response, err)
	if got := listNodes(t, first); len(got) != 1 || got[0].Id != "node-1" {
		t.Errorf("after the removal, the nodes are %+v", got)
	}
	harness.StartJoined(t, harness.NewClusterConfig(t, "node-2"), first)
	if got := listNodes(t, first); len(got) != 2 || got[1].State != client.Active {
		t.Errorf("after it joined again, the nodes are %+v", got)
	}
}

func TestEncryptionKeyIsFixedAfterTheFirstJoinToken(t *testing.T) {
	t.Parallel()
	config := harness.NewClusterConfig(t, "node-1")
	node := harness.Start(t, config)
	node.NewJoinToken()
	node.Stop()
	config.WriteFile(t, "encryption.key", testSecret(9)+"\n")
	requireRefused := func(when string) {
		t.Helper()
		result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
		if result.Code != 1 || !strings.Contains(result.Stderr, `"error":"encryption_key_file: `) || !strings.Contains(result.Stderr, "certificate authority") {
			t.Errorf("%s, the node exited with %d: %s", when, result.Code, result.Stderr)
		}
	}
	requireRefused("with cluster.address")
	config.Unset("cluster.address")
	requireRefused("without cluster.address")
}

func TestNodeCanGetAnAddressForOthersLater(t *testing.T) {
	t.Parallel()
	config := harness.NewClusterConfig(t, "node-1")
	reachable := harness.NewClusterConfig(t, "node-1")
	config.Unset("cluster.address")
	first := harness.Start(t, config)
	response, err := first.AdminClient().CreateJoinTokenWithResponse(t.Context(), client.JoinTokenSettings{})
	requireStatus(t, "a join token of a node without an address", http.StatusConflict, "cluster.address")(response, err)
	createZone(t, first, client.ZoneSettings{Name: "home.example"})

	config.Set("cluster.address", "127.0.0.1:0")
	first.Restart()
	reachable.Set("node.id", "node-2")
	second := harness.StartJoined(t, reachable, first)
	if got := listZones(t, second); len(got) != 1 {
		t.Errorf("the new node has the zones %+v", got)
	}

	second.Stop()
	reachable.Unset("cluster.address")
	result := harness.Run(t, "", "serve", "-bootstrap", reachable.Write(t))
	if result.Code != 1 || !strings.Contains(result.Stderr, "cluster.address: required") {
		t.Errorf("without its address the node exited with %d: %s", result.Code, result.Stderr)
	}
}

func TestEveryNodeDownloadsAndUsesABlocklist(t *testing.T) {
	t.Parallel()
	host := startListHost(t, map[string]string{"/ads": "ads.example\n"})
	upstream := startUpstream(t, answerForLists)
	nodes := harness.StartCluster(t, 2)
	createUpstream(t, nodes[0], "fake", upstream.address)
	node := follower(t, nodes)
	list := createBlocklist(t, node, "ads", host.url("/ads"))
	policy := createPolicy(t, node, client.FilteringPolicySettings{Name: "strict", BlocklistIds: &[]string{list.Id}})
	setDefaultPolicy(t, node, policy.Id)
	waitForSame(t, nodes, func(n *harness.Node) any { return readFiltering(t, n) })
	for _, node := range nodes {
		if got := download(t, node, list.Id); lastError(got) != "" || got.Domains != 1 {
			t.Errorf("the status is %s", describe(got))
		}
		requireBlocked(t, node, stranger, map[string]bool{"ads.example.": true, "news.example.": false})
	}
}

// A service manager starts the node at every boot, also before somebody has joined it.
func TestNodeThatMustNotMakeAClusterWaitsUntilItJoined(t *testing.T) {
	t.Parallel()
	first := harness.Start(t, harness.NewClusterConfig(t, "node-1"))
	config := harness.NewClusterConfig(t, "node-2")
	requireRefused := func(when string) {
		t.Helper()
		const notInACluster = 3
		result := harness.Run(t, "", "serve", "-no-new-cluster", "-bootstrap", config.Write(t))
		if result.Code != notInACluster || !strings.Contains(result.Stderr, "cadastre join") {
			t.Errorf("%s, serve exited with %d: %s", when, result.Code, result.Stderr)
		}
	}

	requireRefused("before the node joined")
	if result := harness.RunJoin(t, config, first, "wrong"); result.Code != 1 {
		t.Fatalf("joining with a wrong token exited with %d: %s", result.Code, result.Stderr)
	}
	requireRefused("after joining failed")

	config.ServeFlags = []string{"-no-new-cluster"}
	second := harness.StartJoined(t, config, first)
	second.Restart()
	if nodes := listNodes(t, first); len(nodes) != 2 {
		t.Errorf("the cluster has the nodes %+v", nodes)
	}
}

func TestNodeThatMustNotMakeAClusterStartsFromARestoredSnapshot(t *testing.T) {
	t.Parallel()
	lost := harness.Start(t, withSnapshots(harness.NewClusterConfig(t, "node-1")))
	createZone(t, lost, client.ZoneSettings{Name: "home.example"})
	file := takeSnapshot(t, lost)
	lost.Stop()

	config := harness.NewClusterConfig(t, "node-1")
	config.ServeFlags = []string{"-no-new-cluster"}
	mustRestore(t, config, file)
	restored := harness.Start(t, config)
	restored.Restart()
	if got := listZones(t, restored); len(got) != 1 {
		t.Errorf("the restored node has the zones %+v", got)
	}
}
