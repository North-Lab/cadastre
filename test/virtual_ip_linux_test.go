package test

import (
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	xipv4 "golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const (
	virtual4 = "10.77.0.53"
	virtual6 = "fd77::53"
	// known is a name in the zone of every site, and knownAddress its only address.
	known        = "www.home.example."
	knownAddress = "192.0.2.80"
	held4        = `cadastre_virtual_ip_held{virtual_ip="lan-` + virtual4 + `"}`
	able4        = `cadastre_virtual_ip_able{virtual_ip="lan-` + virtual4 + `"}`
	// failover is what the Spec allows.
	failover = 3 * time.Second
	// settled is long enough for an election, and to notice that nothing moves.
	settled = 3 * time.Second
	// undisputed is how long one holder must stay alone. Nodes that come equally early can
	// all take the address, but within one advertisement interval of internal/vrrp they
	// hear each other, and all but one give way.
	undisputed = 500 * time.Millisecond
	// ownAddress is the problem of a node whose machine has the virtual IP by itself.
	ownAddress = "is already an address of this machine"
	// noCapabilities is the problem of a node that can never hold a virtual IP.
	noCapabilities = "the process needs CAP_NET_ADMIN and CAP_NET_RAW"
)

// site is three nodes on one segment, and a client that asks them all the time.
type site struct {
	t       *testing.T
	lan     *harness.LAN
	configs []*harness.Config
	nodes   []*harness.Node
}

func newSite(t *testing.T, size int, change func(*harness.Config)) *site {
	t.Helper()
	s := &site{t: t, lan: harness.NewLAN(t)}
	for i := range size {
		config := s.lan.NewConfig(i + 1)
		if change != nil {
			change(config)
		}
		s.configs = append(s.configs, config)
		if i == 0 {
			s.nodes = append(s.nodes, harness.Start(t, config))
		} else {
			s.nodes = append(s.nodes, harness.StartJoined(t, config, s.nodes[0]))
		}
	}
	s.createZone()
	return s
}

func (s *site) createZone() {
	s.t.Helper()
	zone := createZone(s.t, s.nodes[0], client.ZoneSettings{Name: "home.example"})
	createRecordSet(s.t, s.nodes[0], zone.Id, recordSet(known, "A", 60, knownAddress))
}

func (s *site) create(address string, change func(*client.VirtualIPSettings)) client.VirtualIP {
	s.t.Helper()
	wanted := client.VirtualIPSettings{Name: "lan-" + strings.ReplaceAll(address, ":", "-"), Address: address, VirtualRouterId: 53, TakeBackAfter: new(int64(1))}
	if change != nil {
		change(&wanted)
	}
	response, err := s.nodes[0].AdminClient().CreateVirtualIpWithResponse(s.t.Context(), wanted)
	if err != nil {
		s.t.Fatal(err)
	}
	if response.JSON201 == nil {
		s.t.Fatalf("creating a virtual IP answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON201
}

// createHeldBy makes the node the first holder. A preference alone gives it a head start of
// only a tenth of a second. The others cannot take the address while their machines have it
// on another interface, and they lose that only once the node holds it.
func (s *site) createHeldBy(node int, address string, change func(*client.VirtualIPSettings)) client.VirtualIP {
	s.t.Helper()
	others := slices.Delete(slices.Clone(s.configs), node, node+1)
	only := netip.MustParseAddr(address)
	prefix := netip.PrefixFrom(only, only.BitLen()).String()
	for _, other := range others {
		s.lan.RunAt(other, "ip", "address", "add", prefix, "dev", "lo")
	}
	created := s.create(address, change)
	for i := range s.configs {
		if i == node {
			continue
		}
		s.waitForStatus(i, created.Id, "held back", func(v client.VirtualIPStatus) bool {
			problem := deref(v.Problem)
			return v.State == client.Unable && (strings.Contains(problem, ownAddress) || strings.Contains(problem, noCapabilities))
		})
	}
	s.waitForStatus(node, created.Id, "holding the address", func(v client.VirtualIPStatus) bool { return v.State == client.Holding })
	for _, other := range others {
		s.lan.RunAt(other, "ip", "address", "delete", prefix, "dev", "lo")
	}
	for i := range s.configs {
		s.waitForStatus(i, created.Id, "no longer held back", func(v client.VirtualIPStatus) bool {
			return !strings.Contains(deref(v.Problem), ownAddress)
		})
	}
	return created
}

func (s *site) waitForStatus(node int, id, want string, is func(client.VirtualIPStatus) bool) {
	s.t.Helper()
	last, ok := s.pollStatuses(node, func(all []client.VirtualIPStatus) bool {
		i := slices.IndexFunc(all, func(v client.VirtualIPStatus) bool { return v.Id == id })
		return i >= 0 && is(all[i])
	})
	if !ok {
		s.t.Fatalf("node %d says %s, want it %s", node, describe(last), want)
	}
}

// pollStatuses asks the node until its statuses are right, and returns the last ones.
func (s *site) pollStatuses(node int, right func([]client.VirtualIPStatus) bool) (last []client.VirtualIPStatus, ok bool) {
	s.t.Helper()
	for end := time.Now().Add(2 * settled); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		last = s.statuses(node)
		if right(last) {
			return last, true
		}
	}
	return last, false
}

// answers asks once from the client, and reports whether the right answer came.
func (s *site) answers(address string) bool {
	s.t.Helper()
	answer, ok := s.ask(address, known)
	if !ok || answer.RCode != dnsmessage.RCodeSuccess || len(answer.Answers) != 1 {
		return false
	}
	a, ok := answer.Answers[0].Body.(*dnsmessage.AResource)
	return ok && netip.AddrFrom4(a.A).String() == knownAddress
}

// ask reports whether any answer came within 0.1 seconds.
func (s *site) ask(address, name string) (answer dnsmessage.Message, ok bool) {
	s.t.Helper()
	connection, err := s.lan.Dial(s.t.Context(), "udp", net.JoinHostPort(address, "53"))
	if err != nil {
		return answer, false
	}
	defer connection.Close()
	question := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true}, Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}}}
	packet, err := question.Pack()
	if err != nil {
		s.t.Fatal(err)
	}
	connection.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := connection.Write(packet); err != nil {
		return answer, false
	}
	buffer := make([]byte, 512)
	n, err := connection.Read(buffer)
	return answer, err == nil && answer.Unpack(buffer[:n]) == nil && answer.Response
}

// requireAnswers fails unless the client gets answers again in time.
func (s *site) requireAnswers(address, when string, within time.Duration) {
	s.t.Helper()
	start := time.Now()
	for !s.answers(address) {
		if time.Since(start) > within {
			s.t.Fatalf("%s: no answer from %s within %s", when, address, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Logf("%s: %s answered after %s", when, address, time.Since(start).Round(time.Millisecond))
}

// has reports whether the address is on the node's interface.
func (s *site) has(node int, address string) bool {
	s.t.Helper()
	return strings.Contains(s.lan.RunAt(s.configs[node], "ip", "-brief", "address", "show", "dev", "lan0"), " "+address+"/")
}

func (s *site) holders(address string) (holders []int) {
	s.t.Helper()
	for i := range s.configs {
		if s.has(i, address) {
			holders = append(holders, i)
		}
	}
	return holders
}

// holder waits until exactly one node has the address, and no other disputes it.
func (s *site) holder(address string) int {
	s.t.Helper()
	var last []int
	var since time.Time
	for end := time.Now().Add(2 * settled); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		holders := s.holders(address)
		if !slices.Equal(holders, last) {
			last, since = holders, time.Now()
		}
		if len(holders) == 1 && time.Since(since) >= undisputed {
			return holders[0]
		}
	}
	s.t.Fatalf("nodes %v have %s, want one", s.holders(address), address)
	return 0
}

// requireStays fails if the address leaves the node.
func (s *site) requireStays(address string, node int, when string) {
	s.t.Helper()
	for end := time.Now().Add(settled); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if holders := s.holders(address); !slices.Equal(holders, []int{node}) {
			s.t.Fatalf("%s: nodes %v have %s, want only %d", when, holders, address, node)
		}
	}
}

func (s *site) statuses(node int) []client.VirtualIPStatus {
	s.t.Helper()
	response, err := s.nodes[node].AdminClient().ListVirtualIpStatusesWithResponse(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	if response.JSON200 == nil || response.JSON200.NodeId != s.configs[node].Get("node.id") {
		s.t.Fatalf("the status answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.VirtualIps
}

func (s *site) requireStatus(node int, state client.VirtualIPStatusState, problem string) {
	s.t.Helper()
	last, ok := s.pollStatuses(node, func(all []client.VirtualIPStatus) bool {
		return len(all) == 1 && all[0].State == state && strings.Contains(deref(all[0].Problem), problem) && (problem != "" || deref(all[0].Problem) == "")
	})
	if !ok {
		s.t.Errorf("node %d says %s, want %s with %q", node, describe(last), state, problem)
	}
}

// breakDNS drops every query to the node, also its own.
func (s *site) breakDNS(node int) {
	s.t.Helper()
	s.lan.RunAt(s.configs[node], "nft", "table inet broken { chain in { type filter hook input priority 0; udp dport 53 drop; }; }")
}

func (s *site) repairDNS(node int) {
	s.t.Helper()
	s.lan.RunAt(s.configs[node], "nft", "delete table inet broken")
}

// prefer is for a node that is not to take the address back during the test.
func prefer(ids ...string) func(*client.VirtualIPSettings) {
	return func(v *client.VirtualIPSettings) { v.PreferredNodes, v.TakeBackAfter = &ids, new(int64(3600)) }
}

func TestVirtualIPsMoveWhenTheirHolderFails(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		fail   func(s *site)
		within time.Duration
	}{
		"killed":  {func(s *site) { s.nodes[0].Kill() }, failover},
		"stuck":   {func(s *site) { s.nodes[0].Freeze() }, failover},
		"cut off": {func(s *site) { s.lan.CutOff(s.configs[0]) }, failover},
		"not answering": {func(s *site) {
			s.breakDNS(0)
		}, failover},
		// It hands the addresses over.
		"stopped": {func(s *site) { s.nodes[0].Stop() }, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, 3, nil)
			for _, address := range []string{virtual4, virtual6} {
				s.createHeldBy(0, address, prefer("node-1"))
			}
			for _, address := range []string{virtual4, virtual6} {
				if holder := s.holder(address); holder != 0 {
					t.Fatalf("node %d has %s at first", holder, address)
				}
				s.requireAnswers(address, "at first", failover)
			}
			failed := time.Now()
			test.fail(s)
			for _, address := range []string{virtual4, virtual6} {
				s.requireAnswers(address, name, test.within-time.Since(failed))
			}
			for _, address := range []string{virtual4, virtual6} {
				if name == "cut off" {
					// It cannot know, and gives way once it hears the other one.
					s.lan.Reconnect(s.configs[0])
				}
				if holder := s.holder(address); holder == 0 {
					t.Errorf("the node that was %s still has %s", name, address)
				} else {
					s.requireStays(address, holder, "after the move")
				}
			}
		})
	}
}

func TestNodeWhoseDNSRecoversIsReadyAndWaits(t *testing.T) {
	t.Parallel()
	const wait = 6 * time.Second
	for name, takeBackAfter := range map[string]time.Duration{"a long wait": time.Hour, "a short wait": wait} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, 2, nil)
			s.createHeldBy(0, virtual4, func(v *client.VirtualIPSettings) {
				v.PreferredNodes, v.TakeBackAfter = &[]string{"node-1"}, new(int64(takeBackAfter/time.Second))
			})
			s.requireStatus(0, client.Holding, "")
			// So the wait is over, and only the failure can start it again.
			time.Sleep(wait)
			s.breakDNS(0)
			s.requireStatus(0, client.Unable, "the node's own DNS does not answer")
			s.requireStatus(1, client.Holding, "")
			repaired := time.Now()
			s.repairDNS(0)
			s.requireStatus(0, client.Ready, "")
			s.requireStays(virtual4, 1, "after the DNS of the preferred node came back")
			if takeBackAfter > wait {
				return
			}
			s.requireStatus(0, client.Holding, "")
			if took := time.Since(repaired); took < wait {
				t.Errorf("the preferred node took the address back after %s, want at least %s", took, wait)
			}
			s.requireAnswers(virtual4, "after the preferred node took the address back", failover)
		})
	}
}

// The older node stops at a change that the newer one makes, as in the middle of an upgrade.
func TestNodeWhoseStateStoppedHoldsTheAddressOnlyIfNoOtherCan(t *testing.T) {
	t.Parallel()
	s := newSite(t, 2, func(c *harness.Config) {
		if c.Get("node.id") == "node-2" {
			c.UseOlderVersion(t)
		}
	})
	s.createHeldBy(1, virtual4, prefer("node-2"))
	s.requireStatus(1, client.Holding, "")
	requireStatus(t, "a change that the older node cannot read", http.StatusCreated, "")(
		s.nodes[0].AdminClient().CreateAuditRetentionWithResponse(t.Context(), client.AuditRetentionSettings{MaxAgeDays: 1, MaxSizeMib: 1}))
	s.requireStatus(0, client.Holding, "")
	s.requireStatus(1, client.Ready, "this version of Cadastre cannot read the committed change")
	s.requireStays(virtual4, 0, "after the state of the preferred node stopped")
	s.requireAnswers(virtual4, "from the node whose state works", failover)
	requireMetrics(t, s.nodes[1], map[string]float64{held4: 0, able4: 1})

	s.nodes[0].Kill()
	s.requireAnswers(virtual4, "from the node whose state stopped", failover)
	s.requireStatus(1, client.Holding, "this version of Cadastre cannot read the committed change")
	requireMetrics(t, s.nodes[1], map[string]float64{held4: 1, able4: 1})
}

// vrrpPacket is an advertisement of the highest priority for IPv4.
func vrrpPacket(routerID byte, address string) []byte {
	packet := append([]byte{3<<4 | 1, routerID, 255, 1, 0, 50, 0, 0}, netip.MustParseAddr(address).AsSlice()...)
	var sum uint32
	for i := 0; i < len(packet); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(packet[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(packet[6:], ^uint16(sum))
	return packet
}

func TestHolderIgnoresPacketsThatAreNotFromAnotherNode(t *testing.T) {
	t.Parallel()
	const otherAddress = "10.77.0.99"
	for name, test := range map[string]struct {
		nodes    []string
		hopLimit int
		address  string
		ignored  bool
		logged   string
	}{
		"from the segment":       {nil, 255, virtual4, false, ""},
		"from a listed node":     {[]string{"10.77.0.1", "10.77.0.100"}, 255, virtual4, false, ""},
		"from another segment":   {nil, 254, virtual4, true, ""},
		"from a node not listed": {[]string{"10.77.0.1", "10.77.0.2"}, 255, virtual4, true, ""},
		"for another address":    {nil, 255, otherAddress, true, "ignored a VRRP packet"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, 1, nil)
			s.create(virtual4, func(v *client.VirtualIPSettings) {
				if test.nodes != nil {
					v.NodeAddresses = &test.nodes
				}
			})
			s.requireStatus(0, client.Holding, "")
			connection := xipv4.NewPacketConn(s.lan.ListenPacket("ip4:112", "10.77.0.100"))
			if err := connection.SetTTL(test.hopLimit); err != nil {
				t.Fatal(err)
			}
			kept := true
			for end := time.Now().Add(settled); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if _, err := connection.WriteTo(vrrpPacket(53, test.address), nil, &net.IPAddr{IP: net.ParseIP("10.77.0.1")}); err != nil {
					t.Fatal(err)
				}
				kept = kept && s.has(0, virtual4)
			}
			if kept != test.ignored {
				t.Errorf("the holder kept the address: %t, want %t", kept, test.ignored)
			}
			if test.logged != "" {
				s.nodes[0].RequireLogged(test.logged)
			}
		})
	}
}

func TestFrozenHolderGivesWayWhenItRunsAgain(t *testing.T) {
	t.Parallel()
	s := newSite(t, 2, nil)
	s.createHeldBy(0, virtual4, prefer("node-1"))
	s.requireStays(virtual4, 0, "at first")
	s.nodes[0].Freeze()
	s.requireAnswers(virtual4, "frozen", 2*failover)
	for end := time.Now().Add(settled); time.Now().Before(end) && s.has(0, virtual4); {
		time.Sleep(50 * time.Millisecond)
	}
	s.nodes[0].Thaw()
	s.requireStays(virtual4, 1, "after it runs again")
	s.requireStatus(0, client.Ready, "")
	s.requireStatus(1, client.Holding, "")
}

// Specific addresses in dns.listen, listed nodes without multicast, and one node after the other lost.
func TestLastOfThreeNodesHoldsTheVirtualIP(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		address string
		nodes   []string
		listen  string
	}{
		{virtual4, []string{"10.77.0.1", "10.77.0.2", "10.77.0.3"}, "10.77.0.%d:53"},
		{virtual6, []string{"fd77::1", "fd77::2", "fd77::3"}, "[fd77::%d]:53"},
	} {
		t.Run(test.address, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, 3, func(c *harness.Config) {
				number := strings.TrimPrefix(c.Get("node.id").(string), "node-")
				c.Set("dns.listen", []string{strings.Replace(test.listen, "%d", number, 1)})
			})
			for _, config := range s.configs {
				s.lan.RunAt(config, "nft", `table inet unicast {
					chain in { type filter hook input priority 0; ip daddr 224.0.0.18 drop; ip6 daddr ff02::12 drop; }
					chain out { type filter hook output priority 0; ip daddr 224.0.0.18 drop; ip6 daddr ff02::12 drop; }
				}`)
			}
			s.create(test.address, func(v *client.VirtualIPSettings) { v.NodeAddresses = &test.nodes })
			var lost []int
			for range 2 {
				holder := s.holder(test.address)
				s.requireAnswers(test.address, "before a loss", failover)
				s.nodes[holder].Kill()
				lost = append(lost, holder)
				s.requireAnswers(test.address, "after a loss", failover)
			}
			last := 3 - lost[0] - lost[1]
			// The kernel of a dead node keeps the address for a little longer.
			if holder := s.holder(test.address); holder != last {
				t.Errorf("node %d has the address, want %d", holder, last)
			}
			s.requireStays(test.address, last, "with one node left")
			s.requireAnswers(test.address, "with one node left", failover)
		})
	}
}

func TestVirtualIPFollowsItsSettings(t *testing.T) {
	t.Parallel()
	s := newSite(t, 3, nil)
	created := s.create(virtual4, nil)
	first := s.holder(virtual4)
	s.requireStays(virtual4, first, "without a preference")
	admin := s.nodes[first].AdminClient()
	replace := func(change func(*client.VirtualIPSettings)) {
		t.Helper()
		wanted := client.VirtualIPSettings{Name: "lan", Address: virtual4, VirtualRouterId: 53, TakeBackAfter: new(int64(1))}
		change(&wanted)
		requireStatus(t, "changing the virtual IP", 200, "")(admin.ReplaceVirtualIpWithResponse(t.Context(), created.Id, wanted))
	}
	next := (first + 1) % 3
	preferred := []string{s.configs[next].Get("node.id").(string)}
	replace(func(v *client.VirtualIPSettings) { v.PreferredNodes = &preferred })
	for end := time.Now().Add(2 * settled); time.Now().Before(end) && s.holder(virtual4) != next; {
		time.Sleep(20 * time.Millisecond)
	}
	s.requireStays(virtual4, next, "with a preferred node")

	// It comes back only when it has been well for long enough.
	replace(func(v *client.VirtualIPSettings) { v.PreferredNodes, v.TakeBackAfter = &preferred, new(int64(3600)) })
	s.nodes[next].Restart()
	other := s.holder(virtual4)
	if other == next {
		t.Fatal("a node that restarted has the address at once")
	}
	s.requireStays(virtual4, other, "after the preferred node came back")

	const moved = "10.77.0.54"
	admin = s.nodes[other].AdminClient()
	replace(func(v *client.VirtualIPSettings) { v.Address = moved })
	s.requireAnswers(moved, "with another address", 2*failover)
	if left := s.holders(virtual4); len(left) != 0 {
		t.Errorf("nodes %v have the old address", left)
	}
	requireStatus(t, "deleting the virtual IP", 204, "")(admin.DeleteVirtualIpWithResponse(t.Context(), created.Id))
	for end := time.Now().Add(settled); len(s.holders(moved)) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("nodes %v have a deleted virtual IP", s.holders(moved))
		}
	}
}

func TestNodeThatCannotHoldTheVirtualIPSaysWhyAndAnswers(t *testing.T) {
	t.Parallel()
	s := newSite(t, 2, func(c *harness.Config) {
		if c.Get("node.id") == "node-1" {
			c.DropCapabilities(unix.CAP_NET_ADMIN, unix.CAP_NET_RAW)
		}
	})
	s.create(virtual4, prefer("node-1"))
	s.requireStatus(0, client.Unable, noCapabilities)
	s.nodes[0].RequireLogged("this node cannot hold the virtual IP")
	s.requireAnswers("10.77.0.1", "without the privileges", failover)
	s.requireAnswers(virtual4, "from the other node", 2*failover)
}

func TestMetricsShowWhichNodeHoldsAVirtualIPAndWhichCould(t *testing.T) {
	t.Parallel()
	s := newSite(t, 3, func(c *harness.Config) {
		if c.Get("node.id") == "node-3" {
			c.DropCapabilities(unix.CAP_NET_ADMIN, unix.CAP_NET_RAW)
		}
	})
	setQueryLog(t, s.nodes[0], true)
	created := s.createHeldBy(0, virtual4, prefer("node-1"))
	for node, want := range []map[string]float64{{held4: 1, able4: 1}, {held4: 0, able4: 1}, {held4: 0, able4: 0}} {
		requireMetrics(t, s.nodes[node], want)
	}
	time.Sleep(time.Second)
	for i, node := range s.nodes {
		if scraped := scrape(t, node); strings.Contains(scraped, "cadastre_queries_total{") {
			t.Errorf("node %d counts its questions to itself:\n%s", i, scraped)
		}
	}
	s.requireAnswers(virtual4, "with metrics", failover)
	requireCounted(t, s.nodes[0], queries("NOERROR", "local"))
	s.nodes[0].RequireLogged(`"msg":"query"`)
	if log := s.nodes[0].Log(); strings.Contains(log, "self-check") {
		t.Errorf("the query log has the node's questions to itself:\n%s", log)
	}

	s.breakDNS(0)
	requireMetrics(t, s.nodes[0], map[string]float64{held4: 0, able4: 0})
	requireMetrics(t, s.nodes[1], map[string]float64{held4: 1, able4: 1})
	requireStatus(t, "deleting the virtual IP", 204, "")(s.nodes[1].AdminClient().DeleteVirtualIpWithResponse(t.Context(), created.Id))
	waitForMetrics(t, s.nodes[1], func(scraped string) string {
		if strings.Contains(scraped, "cadastre_virtual_ip_") {
			return "\na deleted virtual IP is still there"
		}
		return ""
	})
}

func TestNodeSaysWhatIsWrongWithItsInterface(t *testing.T) {
	t.Parallel()
	s := newSite(t, 1, nil)
	s.create(virtual4, nil)
	s.requireStatus(0, client.Holding, "")
	ip := func(args ...string) { s.t.Helper(); s.lan.RunAt(s.configs[0], "ip", args...) }
	ip("link", "set", "lan0", "down")
	s.requireStatus(0, client.Unable, "is down or has no link")
	ip("link", "set", "lan0", "up")
	s.requireStatus(0, client.Holding, "")

	// An address of the machine itself must not get a lifetime, and stay when Cadastre stops.
	s.create("10.77.0.1", func(v *client.VirtualIPSettings) { v.VirtualRouterId = 54 })
	for end := time.Now().Add(settled); ; time.Sleep(20 * time.Millisecond) {
		if all := s.statuses(0); strings.Contains(deref(all[0].Problem), ownAddress) {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the statuses are %s", describe(all))
		}
	}
	s.nodes[0].Stop()
	if !s.has(0, "10.77.0.1") || s.has(0, virtual4) {
		t.Errorf("the machine's addresses are wrong: %s", s.lan.RunAt(s.configs[0], "ip", "address"))
	}

	s.configs[0].Unset("virtual_ip.interface")
	node := harness.Start(t, s.configs[0])
	s.nodes[0] = node
	node.RequireLogged("virtual_ip.interface is not set")
	s.requireAnswers("10.77.0.1", "without an interface for virtual IPs", failover)
}

func TestVirtualIPOnAMachineWithoutIPv6(t *testing.T) {
	t.Parallel()
	s := &site{t: t, lan: harness.NewLAN(t)}
	config := s.lan.NewConfig(1)
	config.Set("dns.listen", []string{"0.0.0.0:53"})
	s.lan.RunAt(config, "sh", "-c", "echo 1 | tee /proc/sys/net/ipv6/conf/*/disable_ipv6")
	s.configs, s.nodes = []*harness.Config{config}, []*harness.Node{harness.Start(t, config)}
	s.createZone()
	s.create(virtual4, nil)
	s.requireStatus(0, client.Holding, "")
	s.requireStays(virtual4, 0, "without IPv6")
	s.requireAnswers(virtual4, "without IPv6", failover)
}

func TestHolderAnnouncesItsNewMACAddress(t *testing.T) {
	t.Parallel()
	s := newSite(t, 1, nil)
	s.create(virtual4, nil)
	s.requireAnswers(virtual4, "at first", 2*failover)
	// The first announcements, which follow each other closely, would have the new address in any case.
	s.requireStays(virtual4, 0, "before the change")
	s.lan.RunAt(s.configs[0], "ip", "link", "set", "lan0", "address", "02:00:00:00:77:01")
	s.requireAnswers(virtual4, "with another MAC address", failover)
	s.requireStays(virtual4, 0, "with another MAC address")
	s.requireAnswers(virtual4, "a little later", 200*time.Millisecond)
}

func TestSlowQueryDoesNotHoldUpTheVirtualIPs(t *testing.T) {
	t.Parallel()
	s := newSite(t, 1, func(c *harness.Config) { c.Set("dns.listen", []string{"10.77.0.1:53"}) })
	admin := s.nodes[0].AdminClient()
	s.lan.RunAt(s.configs[0], "nft", "table inet silent { chain in { type filter hook input priority 0; udp dport 5353 drop; }; }")
	first := s.create(virtual4, nil)
	s.requireStatus(0, client.Holding, "")
	// Later it would be out of use, which gives an answer at once.
	requireStatus(t, "creating an upstream", 201, "")(admin.CreateUpstreamWithResponse(t.Context(), client.UpstreamSettings{Name: "silent", Address: "127.0.0.1:5353"}))
	if answer, ok := s.ask(virtual4, "slow.example."); ok {
		t.Fatalf("the silent upstream answered: %+v", answer)
	}
	start := time.Now()
	requireStatus(t, "deleting the virtual IP", 204, "")(admin.DeleteVirtualIpWithResponse(t.Context(), first.Id))
	s.create("10.77.0.54", nil)
	s.requireStatus(0, client.Holding, "")
	if took := time.Since(start); took > failover {
		t.Errorf("another virtual IP came after %s", took)
	}
}
