package vrrp

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/virtualips"
)

// segment is a network whose nodes hear each other at once, unless they are cut off.
type segment struct {
	now   time.Time
	nodes []*simulated
	// history has each holder that the clients got to, who are never cut off.
	history []string
	// leader is empty for a while after the last one stopped or was cut off.
	leader     string
	leaderless time.Time
	noLeader   bool
}

type simulated struct {
	*elector
	id           string
	cut, stopped bool
	// outdated is whether its replicated state stopped.
	outdated bool
	contact  leaderContact
}

const step = 10 * time.Millisecond

func newSegment(preferred []string, takeBackAfter time.Duration, ids ...string) *segment {
	s := &segment{now: time.Unix(1_800_000_000, 0), leader: ids[0]}
	for i, id := range ids {
		self := netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})
		n := &simulated{id: id, contact: leaderContact{self: id}}
		n.elector = newElector(candidate{
			self: self, priority: priorityOf(id, preferred), takeBackAfter: takeBackAfter,
			limit: func() uint8 { return n.contact.limit(s.now) }, stateStopped: func() bool { return n.outdated }, steadySince: s.now,
		}, s.now)
		s.nodes = append(s.nodes, n)
	}
	return s
}

func (s *segment) node(id string) *simulated {
	return s.nodes[slices.IndexFunc(s.nodes, func(n *simulated) bool { return n.id == id })]
}

func (s *segment) do(n *simulated, a action) {
	switch a {
	case takeAddress:
		n.took(s.now)
		s.send(n, n.advertised())
	case advertise:
		s.send(n, n.advertised())
	}
}

func (s *segment) send(from *simulated, priority uint8) {
	for _, n := range s.nodes {
		if n != from && !n.stopped && !n.cut && !from.cut {
			s.do(n, n.hear(s.now, from.self, priority, advertisementInterval))
		}
	}
}

func (s *segment) holders() (ids []string) {
	for _, n := range s.nodes {
		if n.holding && !n.stopped {
			ids = append(ids, n.id)
		}
	}
	return ids
}

func (s *segment) run(d time.Duration) {
	for end := s.now.Add(d); s.now.Before(end); s.now = s.now.Add(step) {
		s.elect()
		for _, n := range s.nodes {
			n.contact.observe(s.now, s.leaderOf(n))
			if !n.stopped {
				s.do(n, n.tick(s.now))
			}
		}
		reached := slices.DeleteFunc(s.holders(), func(id string) bool { return s.node(id).cut })
		if len(reached) == 1 && (len(s.history) == 0 || s.history[len(s.history)-1] != reached[0]) {
			s.history = append(s.history, reached[0])
		}
	}
}

// elect replaces a leader that the others have not heard for 2.5 seconds, as Raft does.
func (s *segment) elect() {
	const electionTime = 2500 * time.Millisecond
	if s.leader != "" && (s.node(s.leader).cut || s.node(s.leader).stopped) {
		s.leader, s.leaderless = "", s.now
	}
	if s.leader == "" && s.now.Sub(s.leaderless) >= electionTime {
		if i := slices.IndexFunc(s.nodes, func(n *simulated) bool { return !n.cut && !n.stopped }); i >= 0 {
			s.leader = s.nodes[i].id
		}
	}
}

func (s *segment) leaderOf(n *simulated) string {
	if n.cut || s.noLeader {
		return ""
	}
	return s.leader
}

// restart is what the caller does after a node was down or unwell.
func (s *segment) restart(n *simulated) {
	restarted := n.candidate
	restarted.steadySince = s.now
	n.elector = newElector(restarted, s.now)
	n.stopped = false
}

func (s *segment) require(t *testing.T, when string, want ...string) {
	t.Helper()
	if got := s.holders(); !slices.Equal(got, want) {
		t.Fatalf("%s: %q hold the address, want %q (history %q)", when, got, want, s.history)
	}
}

func TestOneNodeHoldsTheAddress(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"b"}, time.Minute, "a", "b", "c")
	s.run(2 * time.Second)
	s.require(t, "after the start", "b")
	s.node("b").stopped = true
	s.run(1900 * time.Millisecond)
	if len(s.holders()) != 1 {
		t.Fatalf("1.9 seconds after the holder died, %q hold the address", s.holders())
	}
}

func TestEveryPlaceHasItsOwnPriority(t *testing.T) {
	t.Parallel()
	var preferred []string
	for i := range virtualips.MaxPreferredNodes {
		preferred = append(preferred, string(rune('a'+i)))
	}
	above, stoppedAbove := 256, lostLeadership
	for _, node := range append(preferred, "none") {
		priority := priorityOf(node, preferred)
		stopped := stoppedPriority(priority)
		if int(priority) >= above || priority <= foundLongAgo {
			t.Errorf("node %q has the priority %d, and the one before it %d", node, priority, above)
		}
		if int(stopped) >= stoppedAbove || stopped > highestStopped || stopped == givesUp {
			t.Errorf("node %q has the priority %d once its state stopped, and the one before it %d", node, stopped, stoppedAbove)
		}
		above, stoppedAbove = int(priority), int(stopped)
	}
}

func TestNodeWhoseStateWorksComesBeforeOneWhoseStateStopped(t *testing.T) {
	t.Parallel()
	for name, noLeader := range map[string]bool{"with a leader": false, "without a leader": true} {
		s := newSegment([]string{"a", "b"}, time.Hour, "a", "b", "c")
		s.noLeader = noLeader
		s.run(10 * time.Second)
		s.require(t, name+", at first", "a")
		s.node("a").outdated, s.node("b").outdated = true, true
		s.run(3 * time.Second)
		s.require(t, name+", after two states stopped", "c")
		s.node("c").stopped = true
		s.run(2 * time.Second)
		s.require(t, name+", with no other node left", "a")
		s.run(time.Minute)
		s.restart(s.node("c"))
		s.run(3 * time.Second)
		s.require(t, name+", with a node again whose state works", "c")
		s.node("a").outdated = false
		s.run(time.Minute)
		s.require(t, name+", once the state works again", "c")
		if !slices.Equal(s.history, []string{"a", "c", "a", "c"}) {
			t.Errorf("%s: the address went to %q", name, s.history)
		}
	}
}

func TestNodeWhoseStateRecoversWaitsBeforeItTakesTheAddressBack(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Minute, "a", "b")
	s.run(10 * time.Second)
	s.node("a").outdated = true
	s.run(time.Hour)
	s.require(t, "after the state stopped", "b")
	s.node("a").outdated = false
	s.run(55 * time.Second)
	s.require(t, "before the wait is over", "b")
	s.run(10 * time.Second)
	s.require(t, "after the wait", "a")
}

func TestAddressStaysWhereItIsWhenEveryStateStopped(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Second, "a", "b", "c")
	s.node("a").stopped = true
	s.run(10 * time.Second)
	holder := s.holders()[0]
	for _, n := range s.nodes {
		n.outdated = true
	}
	s.restart(s.node("a"))
	s.run(time.Hour)
	s.require(t, "after every state stopped", holder)
	if len(s.history) != 1 {
		t.Errorf("the address went to %q", s.history)
	}
}

func TestHandoverIsAtOnce(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a", "b"}, time.Minute, "a", "b", "c")
	s.run(2 * time.Second)
	s.send(s.node("a"), givesUp)
	s.node("a").stopped = true
	s.run(200 * time.Millisecond)
	s.require(t, "0.2 seconds after a clean shutdown", "b")
}

func TestPreferredNodeTakesTheAddressBackOnceItIsSteady(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Minute, "a", "b")
	s.run(2 * time.Second)
	s.node("a").stopped = true
	s.run(10 * time.Second)
	s.restart(s.node("a"))
	s.run(59 * time.Second)
	s.require(t, "before the wait is over", "b")
	s.run(5 * time.Second)
	s.require(t, "after the wait", "a")
}

func TestNodesWithoutPreferenceNeverTakeTheAddressBack(t *testing.T) {
	t.Parallel()
	s := newSegment(nil, time.Second, "a", "b", "c")
	s.run(3 * time.Second)
	first := s.node(s.holders()[0])
	first.stopped = true
	s.run(3 * time.Second)
	s.restart(first)
	s.run(time.Hour)
	if len(s.history) != 2 {
		t.Errorf("the address went to %q", s.history)
	}
}

// Each failure must cost at most the move away from the node that fails.
func TestUnstableNodeDoesNotMakeTheAddressBounce(t *testing.T) {
	t.Parallel()
	for name, unstable := range map[string]struct{ fail, recover func(*segment, *simulated) }{
		"it crashes": {
			func(_ *segment, n *simulated) { n.stopped = true },
			func(s *segment, n *simulated) { s.restart(n) },
		},
		"its network breaks": {
			func(_ *segment, n *simulated) { n.cut = true },
			func(_ *segment, n *simulated) { n.cut = false },
		},
	} {
		s := newSegment([]string{"a"}, 5*time.Minute, "a", "b", "c")
		s.run(10 * time.Second)
		for i := range 30 {
			unstable.fail(s, s.node("a"))
			// From just long enough for a move to longer than an election takes.
			s.run(2*time.Second + time.Duration(i%10)*time.Second/2)
			unstable.recover(s, s.node("a"))
			s.run(time.Minute)
			if len(s.holders()) != 1 {
				t.Fatalf("%s: %q hold the address", name, s.holders())
			}
		}
		if len(s.history) != 2 {
			t.Errorf("%s: the address went to %q", name, s.history)
		}
		s.run(5 * time.Minute)
		s.require(t, name+", and then no more", "a")
	}
}

func TestNodeThatWasCutOffGivesWayAfterASplit(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a", "b"}, 5*time.Minute, "a", "b", "c")
	s.run(2 * time.Second)
	s.node("a").stopped = true
	s.run(time.Minute)
	s.require(t, "after a died", "b")
	s.node("b").cut = true
	s.run(10 * time.Second)
	s.require(t, "during the split", "b", "c")
	s.node("b").cut = false
	s.run(time.Second)
	s.require(t, "after the split", "c")
}

func TestAddressStaysWhereItIsWithoutALeader(t *testing.T) {
	t.Parallel()
	s := newSegment(nil, time.Second, "a", "b", "c")
	s.run(3 * time.Second)
	holder := s.holders()[0]
	// The holder is the first to notice.
	s.node(holder).limit = func() uint8 { return withoutLeader }
	s.run(10 * time.Second)
	s.noLeader = true
	s.run(10 * time.Second)
	s.require(t, "without a leader", holder)
	s.node(holder).stopped = true
	s.run(2 * time.Second)
	if got := s.holders(); len(got) != 1 {
		t.Errorf("without a leader and the holder, %q hold the address", got)
	}
	if len(s.history) != 2 {
		t.Errorf("the address went to %q", s.history)
	}
}

func TestNodeThatDidNotRunDropsTheAddress(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Minute, "a", "b")
	s.run(2 * time.Second)
	a := s.node("a")
	if got := a.tick(s.now.Add(5 * time.Second)); got != dropAddress || a.holding {
		t.Errorf("the holder did %v after 5 seconds without a turn", got)
	}
	b := s.node("b")
	if got := b.tick(s.now.Add(10 * time.Second)); got != nothing {
		t.Errorf("another node did %v after 10 seconds without a turn", got)
	}
}

func TestHolderThatDidNotRunGivesWayToWhomItHears(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Minute, "a", "b")
	s.run(10 * time.Second)
	a, b := s.node("a"), s.node("b")
	// The packet of the new holder can come before a's own timer.
	later := s.now.Add(5 * time.Second)
	if got := a.hear(later, b.self, b.advertised(), advertisementInterval); got != dropAddress || a.holding {
		t.Errorf("the holder did %v when it heard another one after 5 seconds without a turn", got)
	}
}

func TestNodeThatDidNotRunListensBeforeItTakesTheAddress(t *testing.T) {
	t.Parallel()
	s := newSegment(nil, time.Minute, "a", "b")
	s.run(10 * time.Second)
	other := s.node("a")
	if other.holding {
		other = s.node("b")
	}
	for pause := time.Duration(0); pause < 10*time.Second; pause += 100 * time.Millisecond {
		elector := *other.elector
		// The last packet of the holder came just before the pause.
		elector.hear(s.now, s.node(s.holders()[0]).self, otherPriority, advertisementInterval)
		if got := elector.tick(s.now.Add(pause)); pause > 1200*time.Millisecond && got != nothing {
			t.Errorf("after %s without a turn, the node did %v before it could hear the holder", pause, got)
		}
	}
}

func TestPreferredNodeWithoutALeaderLeavesTheAddressAlone(t *testing.T) {
	t.Parallel()
	s := newSegment([]string{"a"}, time.Minute, "b", "a", "c")
	s.node("a").limit = func() uint8 { return withoutLeader }
	s.node("a").stopped = true
	s.run(5 * time.Second)
	s.restart(s.node("a"))
	s.run(time.Hour)
	if len(s.history) != 1 {
		t.Errorf("the address went to %q", s.history)
	}
}
