package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/snapshots"
)

// upgradable is a node whose version a test can change between two starts.
type upgradable struct {
	*Node
	t       *testing.T
	id      string
	dataDir string
	address string
	keeper  *snapshots.Keeper
	logged  *safeBuffer
	stopped bool
	// stopFollowing ends FollowFormats and waits for it, as serve does before it closes a node.
	stopFollowing func()
	// full is whether its disk looks full.
	full atomic.Bool
	// settle is how long the next start of the node lets every node work before a format starts.
	settle time.Duration
}

func newUpgradable(t *testing.T, id string) *upgradable {
	return &upgradable{t: t, id: id, dataDir: t.TempDir(), address: "127.0.0.1:0", logged: &safeBuffer{}, settle: 300 * time.Millisecond}
}

// tryStart opens the node with a version that reads formats up to the newest one.
func (u *upgradable) tryStart(newest int, snapshotDir string) error {
	u.t.Helper()
	listener, err := net.Listen("tcp", u.address)
	if err != nil {
		return err
	}
	u.address = listener.Addr().String()
	log := slog.New(slog.NewTextHandler(u.logged, nil))
	node, err := Open(Options{
		DataDir: u.dataDir, ID: u.id, Secrets: newSecrets(u.t, 1), Events: events.NewStream(), Log: log, Listener: listener,
		newest: newest, settle: u.settle, poll: 50 * time.Millisecond, retry: 200 * time.Millisecond,
		free: func(string) (uint64, error) {
			if u.full.Load() {
				return 0, nil
			}
			return minFree, nil
		},
	})
	if err != nil {
		return err
	}
	if err := node.WaitUntilReady(u.t.Context()); err != nil {
		return errors.Join(err, node.Close())
	}
	u.Node, u.stopped = node, false
	u.keeper = snapshots.New(snapshots.Options{Directory: snapshotDir, NodeID: u.id, Source: node, Log: log})
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		node.FollowFormats(ctx, u.keeper)
	}()
	u.stopFollowing = func() {
		stop()
		<-ended
	}
	u.t.Cleanup(u.stop)
	return nil
}

func (u *upgradable) start(newest int, snapshotDir string) {
	u.t.Helper()
	if err := u.tryStart(newest, snapshotDir); err != nil {
		u.t.Fatalf("starting %s with format %d: %v", u.id, newest, err)
	}
}

func (u *upgradable) stop() {
	if u.Node != nil && !u.stopped {
		u.stopped = true
		u.stopFollowing()
		u.Close()
	}
}

func (u *upgradable) join(through *upgradable, newest int) error {
	u.t.Helper()
	_, value, err := through.CreateJoinToken(origin, time.Hour)
	if err != nil {
		u.t.Fatal(err)
	}
	return Join(u.t.Context(), JoinOptions{DataDir: u.dataDir, ID: u.id, Secrets: newSecrets(u.t, 1), Address: through.address, Token: value, newest: newest})
}

func (u *upgradable) uses(format int) func() bool {
	return func() bool { return u.state.nodes.Format().Number == format }
}

// newTwo returns two nodes of the first version.
func newTwo(t *testing.T) (first, second *upgradable) {
	t.Helper()
	first, second = newUpgradable(t, "node-1"), newUpgradable(t, "node-2")
	first.start(1, "")
	if err := second.join(first, 1); err != nil {
		t.Fatal(err)
	}
	second.start(1, "")
	return first, second
}

func newThree(t *testing.T) (first, second, third *upgradable) {
	t.Helper()
	first, second = newTwo(t)
	third = newUpgradable(t, "node-3")
	if err := third.join(first, 1); err != nil {
		t.Fatal(err)
	}
	third.start(1, "")
	return first, second, third
}

func TestFormatStartsOnceEveryNodeIsUpgraded(t *testing.T) {
	t.Parallel()
	first, second := newTwo(t)
	createHome(t, first.Node)
	directories := map[string]string{"node-1": t.TempDir(), "node-2": t.TempDir()}
	first.stop()
	first.start(2, directories["node-1"])
	// Going back and forth before the start works.
	first.stop()
	first.start(1, "")
	first.stop()
	first.start(2, directories["node-1"])
	if waits := first.Status().Format.Waits; !strings.Contains(waits, "node-2") {
		t.Errorf("while node-2 is not upgraded, the format waits with the reason %q", waits)
	}
	if _, err := second.ChangeZones(origin, address("1", "www.home.example", "192.0.2.1")); err != nil {
		t.Errorf("a change through the older node gives %v", err)
	}
	second.stop()
	second.start(2, directories["node-2"])
	for _, node := range []*upgradable{first, second} {
		eventually(t, node.id+" uses format 2", node.uses(2))
	}
	started := first.state.nodes.Format()
	if _, err := first.ChangeZones(origin, address("2", "later.home.example", "192.0.2.2")); err != nil {
		t.Fatal(err)
	}

	// Each node with a directory has the state from before, in the old format.
	for id, directory := range directories {
		var files []string
		eventually(t, id+" has a snapshot", func() bool {
			files, _ = filepath.Glob(filepath.Join(directory, "*.snapshot"))
			return len(files) > 0
		})
		for _, file := range files {
			header, content, err := snapshots.Read(file)
			if err != nil {
				t.Fatal(err)
			}
			if text := string(content); strings.Contains(text, `"format":`) || strings.Contains(text, "later.home.example") || !strings.Contains(text, "www.home.example") || strings.Contains(text, "sealed_key") {
				t.Errorf("%s has %s", file, text)
			}
			if err := Restore(RestoreOptions{DataDir: t.TempDir(), ID: "again", Secrets: newSecrets(t, 1), TakenAt: header.TakenAt, newest: 1}, bytes.NewReader(content)); err != nil {
				t.Errorf("the version before cannot restore %s: %v", file, err)
			}
		}
	}
	if file, err := os.Stat(filepath.Join(directories[started.NodeID], started.Snapshot)); err != nil || file.IsDir() {
		t.Errorf("the start names the snapshot %q of %s: %v", started.Snapshot, started.NodeID, err)
	}
	entries, _, err := first.AuditHistory(audit.Query{Object: "format", Limit: 10})
	if err != nil || len(entries) != 1 || entries[0].Route != audit.Cluster {
		t.Errorf("the audit history has %+v, %v", entries, err)
	}

	// The newer version starts again, and the older one refuses.
	for _, node := range []*upgradable{first, second} {
		node.stop()
		err := node.tryStart(1, "")
		if !errors.Is(err, ErrWrongFormat) || !strings.Contains(err.Error(), "too old") || !strings.Contains(err.Error(), started.Snapshot) || !strings.Contains(err.Error(), started.NodeID) {
			t.Errorf("after the start, %s starts with the version before with the error %v", node.id, err)
		}
	}
	if err := first.tryStartInBackground(2); err != nil {
		t.Error(err)
	}
	second.start(2, "")
}

// tryStartInBackground is for a node that needs another one to get ready.
func (u *upgradable) tryStartInBackground(newest int) error {
	started := make(chan error, 1)
	go func() { started <- u.tryStart(newest, "") }()
	select {
	case err := <-started:
		return err
	case <-time.After(15 * time.Second):
		return errors.New("the node does not get ready")
	}
}

func TestFormatWaitsForASnapshotDirectory(t *testing.T) {
	t.Parallel()
	node := newUpgradable(t, "node-1")
	node.start(1, "")
	node.stop()
	node.start(2, "")
	eventually(t, "the format waits for a directory", func() bool { return strings.Contains(node.Status().Format.Waits, "snapshots.directory") })
	time.Sleep(5 * node.poll)
	if count := strings.Count(node.logged.String(), "has no snapshots.directory"); count != 1 || !node.uses(1)() {
		t.Errorf("the reason is logged %d times, and the format is %d", count, node.state.nodes.Format().Number)
	}
	node.stop()
	node.start(2, t.TempDir())
	eventually(t, "the format starts", node.uses(2))
}

func TestFormatWaitsUntilTheSnapshotBeforeItWorks(t *testing.T) {
	t.Parallel()
	node := newUpgradable(t, "node-1")
	node.start(1, "")
	node.stop()
	inTheWay := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(inTheWay, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(inTheWay, "snapshots")
	node.start(2, directory)
	eventually(t, "the format waits and says why", func() bool {
		waits := node.Status().Format.Waits
		return strings.Contains(waits, "the snapshot before it failed") && strings.Contains(waits, "not a directory")
	})
	time.Sleep(2 * node.retry)
	if !node.uses(1)() {
		t.Fatal("the format has started without a snapshot")
	}
	if err := os.Remove(inTheWay); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the format starts", node.uses(2))
	if _, err := os.Stat(filepath.Join(directory, node.state.nodes.Format().Snapshot)); err != nil {
		t.Error(err)
	}
}

func leaderAmong(t *testing.T, all ...*upgradable) (leader *upgradable, others []*upgradable) {
	t.Helper()
	eventually(t, "one of the nodes leads", func() bool {
		leader, others = nil, nil
		for _, node := range all {
			if node.raft.State() == raft.Leader {
				leader = node
			} else {
				others = append(others, node)
			}
		}
		return leader != nil
	})
	return leader, others
}

func TestNodeCanGoBackWhileAFormatWaitsForEveryNodeToWork(t *testing.T) {
	t.Parallel()
	first, second, third := newThree(t)
	createHome(t, first.Node)
	for _, node := range []*upgradable{first, second, third} {
		node.settle = time.Hour
		node.stop()
		node.start(2, t.TempDir())
	}
	leader, others := leaderAmong(t, first, second, third)
	other := others[0]
	startsAt := func(after time.Time) (at time.Time) {
		t.Helper()
		eventually(t, "the format has a later time to start at", func() bool {
			_, rest, _ := strings.Cut(leader.Status().Format.Waits, "format 2 starts at ")
			text, _, _ := strings.Cut(rest, " ")
			at, _ = time.Parse(time.RFC3339, text)
			return at.After(after)
		})
		return at
	}
	before := startsAt(time.Time{})
	other.stop()
	eventually(t, "the format waits for the node that is off", func() bool {
		return strings.Contains(leader.Status().Format.Waits, "until these nodes work: "+other.id)
	})
	// The reason has whole seconds.
	time.Sleep(1100 * time.Millisecond)
	other.start(2, t.TempDir())
	startsAt(before)

	other.stop()
	other.start(1, "")
	eventually(t, "the format waits for the node that went back", func() bool {
		return strings.Contains(leader.Status().Format.Waits, "cannot read format 2 yet: "+other.id)
	})
	if _, err := other.ChangeZones(origin, address("1", "www.home.example", "192.0.2.1")); err != nil {
		t.Errorf("a change through the node that went back gives %v", err)
	}
	if !leader.uses(1)() || !other.uses(1)() {
		t.Error("the format has started")
	}
}

func TestLeaderWithAFullDiskCountsTheNodesThatCouldTakeOver(t *testing.T) {
	t.Parallel()
	first, second, third := newThree(t)
	leader, others := leaderAmong(t, first, second, third)
	leader.full.Store(true)
	time.Sleep(2 * roomPoll)
	if !leader.Status().HasQuorum {
		t.Error("the leader has no quorum, although one of two others can take over")
	}
	others[0].full.Store(true)
	eventually(t, "the leader has no quorum", func() bool { return !leader.Status().HasQuorum })
	if leader.raft.State() != raft.Leader {
		t.Error("the node does not lead any more")
	}
	others[0].full.Store(false)
	eventually(t, "the leader has a quorum again", func() bool { return leader.Status().HasQuorum })
}

func TestNodeSaysThatItHasNoStateFromBeforeAFormat(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	if err := openReady(t, dataDir).Close(); err != nil {
		t.Fatal(err)
	}
	node, logged := openLogged(t, dataDir, 2)
	defer node.Close()
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	node.starting.copies <- stateBefore{}
	change := nodes.Change{Operation: nodes.StartFormat, Format: &nodes.Format{Number: 2, Snapshot: "s", NodeID: "node-1"}}
	if _, err := node.commitWith(logEntry{Origin: node.ownOrigin("node-1"), Nodes: &change}, node.proposeAsLeader); err != nil {
		t.Fatal(err)
	}
	if text := logged.String(); !strings.Contains(text, "the state from before the new format could not be written") {
		t.Errorf("the log has nothing about it: %s", text)
	}
}

func TestNodeThatIsOffHoldsUpAFormat(t *testing.T) {
	t.Parallel()
	first, second := newTwo(t)
	third := newUpgradable(t, "node-3")
	if err := third.join(first, 2); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*upgradable{first, second} {
		node.stop()
		node.start(2, t.TempDir())
	}
	leader := func() *upgradable {
		if first.raft.State() == raft.Leader {
			return first
		}
		return second
	}
	// It has joined with a version that can read the format, and has not started.
	eventually(t, "the format waits for node-3", func() bool { return strings.Contains(leader().Status().Format.Waits, "node-3") })
	if !first.uses(1)() {
		t.Error("the format has started")
	}
	third.start(2, "")
	eventually(t, "the format starts", first.uses(2))
	eventually(t, "node-3 uses the format", third.uses(2))
}

func TestVersionThatCannotTakePartIsRefused(t *testing.T) {
	t.Parallel()
	leader := newUpgradable(t, "node-1")
	leader.start(2, t.TempDir())
	// A new cluster begins with the newest format.
	if !leader.uses(2)() {
		t.Fatalf("a new cluster uses format %d", leader.state.nodes.Format().Number)
	}
	for newest, want := range map[int]string{1: "too old", 4: "too new"} {
		if err := newUpgradable(t, "other").join(leader, newest); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("joining with a version that reads formats up to %d gives %v", newest, err)
		}
	}
	node := newUpgradable(t, "node-2")
	if err := node.join(leader, 2); err != nil {
		t.Fatal(err)
	}
	// Its disk does not say yet that it needs format 2.
	for newest, want := range map[int]string{1: "too old", 4: "too new"} {
		if err := node.tryStart(newest, ""); !errors.Is(err, ErrWrongFormat) || !strings.Contains(err.Error(), want) {
			t.Errorf("starting with a version that reads formats up to %d gives %v", newest, err)
		}
	}
	// Such a node may be started again and again, which must not fill the log.
	before := leader.raft.LastIndex()
	for _, newest := range []int{1, 4} {
		if err := leader.hearVersion(identityOf(t, leader.Node, "node-2"), nodes.Reads{Format: newest, Count: 100}); wrongFormat(err) == nil {
			t.Errorf("a version that reads formats up to %d is refused with %v", newest, err)
		}
	}
	if after := leader.raft.LastIndex(); after != before {
		t.Errorf("the refusals made the log %d entries longer", after-before)
	}
	node.start(3, "")
	leader.stop()
	node.stop()
	if err := leader.tryStart(1, ""); !errors.Is(err, ErrWrongFormat) {
		t.Errorf("the version before starts on a disk with format 2: %v", err)
	}
}

func TestSkippedFormatIsRefusedOnASingleNode(t *testing.T) {
	t.Parallel()
	node := newUpgradable(t, "node-1")
	node.start(1, "")
	node.stop()
	if err := node.tryStart(3, ""); !errors.Is(err, ErrWrongFormat) {
		t.Errorf("a version that skips a format starts with %v", err)
	}
	node.start(2, "")
}

func TestEntryInANewerFormatIsKnownBeforeItIsStored(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	s := openTestStore(t, dataDir)
	var needed []int
	s.formatNeeded = func(number int) {
		if last, err := s.LastIndex(); err != nil || last != 1 {
			t.Errorf("the connections close with %d entries in the log, %v", last, err)
		}
		needed = append(needed, number)
	}
	if err := s.StoreLogs(entries(1, 1)); err != nil || needed != nil {
		t.Fatalf("an entry in format 1 needs %v, %v", needed, err)
	}
	newer := &raft.Log{Index: 2, Term: 1, Extensions: extensionsFor(2)}
	if err := s.StoreLogs([]*raft.Log{newer}); err != nil || !slices.Equal(needed, []int{2}) {
		t.Fatalf("an entry in format 2 needs %v, %v", needed, err)
	}
	if _, err := s.need(nodes.Format{Number: 2, Snapshot: "s", NodeID: "node-1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := openTestStore(t, dataDir).needed; got != (nodes.Format{Number: 2, Snapshot: "s", NodeID: "node-1"}) {
		t.Errorf("after a restart, the disk needs %+v", got)
	}
}

// The node stops after it has stored the first entry in the new format, and before it has
// applied the start.
func TestOlderVersionNamesTheSnapshotOfAStartThatWasNotApplied(t *testing.T) {
	t.Parallel()
	node := newUpgradable(t, "node-1")
	s := openTestStore(t, node.dataDir)
	log := entries(1, 1, 2, 3, 4)
	log[1].Data = []byte(`{"time":"2027-01-01T00:00:00Z","nodes":{"operation":"start-format","format":{"number":2,"snapshot":"before.snapshot","node_id":"node-7"}}}`)
	log[3].Extensions = extensionsFor(2)
	if err := errors.Join(s.StoreLogs(log), s.Close()); err != nil {
		t.Fatal(err)
	}
	err := node.tryStart(1, "")
	if !errors.Is(err, ErrWrongFormat) || !strings.Contains(err.Error(), "before.snapshot") || !strings.Contains(err.Error(), "node-7") {
		t.Errorf("the version before is refused with %v", err)
	}
}

func TestVersionCountsEachChangeOnce(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	for i, step := range []struct {
		newest  int
		version string
		count   uint64
	}{{1, "a", 1}, {1, "a", 1}, {2, "b", 2}, {2, "c", 3}, {1, "a", 4}} {
		s := openTestStore(t, dataDir)
		got, err := s.ownVersion(step.newest, step.version)
		if err := errors.Join(err, s.Close()); err != nil {
			t.Fatal(err)
		}
		if want := (nodes.Reads{Format: step.newest, Version: step.version, Count: step.count}); got != want {
			t.Errorf("start %d says %+v, want %+v", i, got, want)
		}
	}
}

func TestStateStopsAtWhatIsInANewerFormat(t *testing.T) {
	t.Parallel()
	start := []byte(`{"time":"2027-01-01T00:00:00Z","nodes":{"operation":"start-format","format":{"number":2,"snapshot":"s","node_id":"node-1"}}}`)
	for name, do := range map[string]func(*replicatedState){
		"an entry": func(s *replicatedState) {
			s.Apply(&raft.Log{Index: 1, Data: []byte(`{"login":{}}`), Extensions: extensionsFor(2)})
		},
		"the start": func(s *replicatedState) { s.Apply(&raft.Log{Index: 1, Data: start}) },
		"a snapshot": func(s *replicatedState) {
			s.Restore(io.NopCloser(strings.NewReader(`{"format":{"number":2,"snapshot":"s"},"future":{}}`)))
		},
	} {
		state := newState()
		do(state)
		if err := state.unreadable(); err == nil || !strings.Contains(err.Error(), "format 2") {
			t.Errorf("after %s in format 2, the state has the fault %v", name, err)
		}
	}
}

func TestRequestThatSaysNothingAboutTheVersionStopsNobody(t *testing.T) {
	t.Parallel()
	leader := openLeader(t)
	_, node := join(t, leader, "node-2")
	before := leader.raft.LastIndex()
	for _, reads := range []nodes.Reads{{}, {Format: 1}, {Count: 7}} {
		if _, err := leader.attend(node, attendance{Address: "127.0.0.1:1", Reads: reads}); err == nil {
			t.Errorf("a node that says %+v can take part", reads)
		}
	}
	if err := leader.state.unreadable(); err != nil {
		t.Errorf("the leader's state stopped: %v", err)
	}
	var entry raft.Log
	for index := before + 1; index <= leader.raft.LastIndex(); index++ {
		if err := leader.store.GetLog(index, &entry); err == nil && entry.Type == raft.LogCommand {
			t.Errorf("the log has %s", entry.Data)
		}
	}
}

func TestFormatWaitsWhileTheLeaderHasNoRoom(t *testing.T) {
	t.Parallel()
	node := newUpgradable(t, "node-1")
	node.start(1, "")
	node.stop()
	directory := t.TempDir()
	node.start(2, directory)
	node.full.Store(true)
	eventually(t, "the format waits for the node", func() bool {
		return strings.Contains(node.Status().Format.Waits, "until these nodes work: node-1")
	})
	if files, err := os.ReadDir(directory); len(files) != 0 || err != nil {
		t.Errorf("the node took the snapshots %v, %v", files, err)
	}
	node.full.Store(false)
	eventually(t, "the format starts", node.uses(2))
}

// A virtual machine that is put back to an earlier time forgets what it said since.
func TestDiskThatWasPutBackCountsOn(t *testing.T) {
	t.Parallel()
	first, second := newTwo(t)
	for _, node := range []*upgradable{second, first} {
		node.stop()
		node.start(2, "")
		if err := node.store.writeJSON(versionKey, nodes.Reads{Format: 1, Count: 1}); err != nil {
			t.Fatal(err)
		}
		node.stop()
		node.start(1, "")
		eventually(t, node.id+" is known to be back", func() bool {
			roster := first.state.nodes.Roster()
			said, _ := roster.Named(node.id)
			return said.Reads == nodes.Reads{Format: 1, Count: 3}
		})
	}
	before := first.raft.LastIndex()
	if err := first.hearVersion(identityOf(t, first.Node, "node-2"), nodes.Reads{Format: 2, Count: 2}); !isOldCount(err) {
		t.Errorf("what the node said before gives %v", err)
	}
	if after := first.raft.LastIndex(); after != before {
		t.Errorf("a refusal made the log %d entries longer", after-before)
	}
}

func TestVersionThatStartedWithoutALeaderIsRefusedLater(t *testing.T) {
	t.Parallel()
	first, second := newTwo(t)
	first.stop()
	second.stop()
	second.start(3, "")
	// The refused node can win the election, and then the other one waits until it is gone.
	ready := make(chan error, 1)
	go func() { ready <- first.tryStart(1, "") }()
	select {
	case err := <-second.Refused():
		if !errors.Is(err, ErrWrongFormat) || !strings.Contains(err.Error(), "too new") {
			t.Errorf("the node is refused with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the node goes on although its version cannot take part")
	}
	second.stop()
	if err := <-ready; err != nil {
		t.Errorf("the other node starts with %v", err)
	}
}

// Only the log of the node that went back has the start, so it leads and applies that
// itself, before anyone can refuse it.
func TestVersionThatFindsTheStartInItsOwnLogStops(t *testing.T) {
	t.Parallel()
	first, second := newTwo(t)
	for _, node := range []*upgradable{first, second} {
		node.stop()
		node.start(2, "")
	}
	eventually(t, "node-2 knows that both can read format 2", func() bool {
		return len(second.state.nodes.Roster().CannotRead(2)) == 0
	})
	first.stop()
	second.stop()
	s := openTestStore(t, second.dataDir)
	last, err := s.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	term, err := s.GetUint64([]byte(termKey))
	if err != nil {
		t.Fatal(err)
	}
	start := &raft.Log{Index: last + 1, Term: term, Data: []byte(`{"time":"2027-01-01T00:00:00Z","nodes":{"operation":"start-format","format":{"number":2,"snapshot":"before.snapshot","node_id":"node-1"}}}`)}
	if err := errors.Join(s.StoreLog(start), s.Close()); err != nil {
		t.Fatal(err)
	}
	second.start(1, "")
	ready := make(chan error, 1)
	go func() { ready <- first.tryStart(2, "") }()
	select {
	case err := <-second.Refused():
		if !errors.Is(err, ErrWrongFormat) || !strings.Contains(err.Error(), "too old") || !strings.Contains(err.Error(), "before.snapshot") {
			t.Errorf("the node stops with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the node goes on although its version is too old")
	}
	second.stop()
	if err := <-ready; err != nil {
		t.Errorf("the other node starts with %v", err)
	}
}

// keptData has the data directories that TestDataInEveryFormatLoads in test/ writes. Their
// encryption key is that of its harness.
const keptData = "../../test/testdata"

// No file of a snapshot has the roster, the join tokens and the cluster CA. A node has them
// only in its log, and once Raft has compacted that, only in Raft's own snapshot.
func TestCompactedDataHasWhatOnlyTheNodesOfAClusterShare(t *testing.T) {
	t.Parallel()
	for format := max(1, formats.Newest-1); format <= formats.Newest; format++ {
		// The next change removes the join token once that has expired, so the clock stays at
		// the time of the data.
		written, _, err := snapshots.Read(filepath.Join(keptData, fmt.Sprintf("format-%d", format), "state.snapshot"))
		if err != nil {
			t.Fatal(err)
		}
		shared := map[string]nodes.Snapshot{}
		for _, kept := range []string{"data", "compacted"} {
			dataDir := t.TempDir()
			from := filepath.Join(keptData, fmt.Sprintf("format-%d", format), kept)
			if err := os.CopyFS(dataDir, os.DirFS(from)); err != nil {
				t.Fatal(err)
			}
			if kept == "compacted" {
				requireReads(t, requireCompactedSnapshot(t, dataDir), nodes.Reads{Format: format, Version: "(devel)", Count: 1})
			}
			node, err := Open(Options{
				DataDir: dataDir, ID: "node-1", Secrets: newSecrets(t, 7), Events: events.NewStream(), Log: slog.New(slog.DiscardHandler),
				Now: func() time.Time { return written.TakenAt },
			})
			if err != nil {
				t.Fatal(err)
			}
			err = node.WaitUntilReady(t.Context())
			shared[kept] = node.state.nodes.Snapshot()
			if err := errors.Join(err, node.Close()); err != nil {
				t.Fatalf("starting on %s: %v", from, err)
			}
		}
		got := shared["compacted"]
		if len(got.Roster.Nodes) != 1 || got.Roster.Nodes[0].Reads.Format != formats.Newest || len(got.Roster.Authority.Certificate) == 0 || len(got.Tokens) == 0 {
			t.Errorf("in format %d, the compacted data has %+v", format, got)
		}
		if !reflect.DeepEqual(got, shared["data"]) {
			t.Errorf("in format %d, the compacted data has %+v, and the log %+v", format, got, shared["data"])
		}
	}
}

// requireReads restores Raft's snapshot without a node, because a node that starts says
// anew what it reads, which would hide that the snapshot's own was lost.
func requireReads(t *testing.T, content io.ReadCloser, want nodes.Reads) {
	t.Helper()
	state := newState()
	if err := state.restore(content); err != nil {
		t.Fatal(err)
	}
	if node, ok := state.nodes.Roster().Named("node-1"); !ok || node.Reads != want {
		t.Errorf("the snapshot is restored with %+v, want what node-1 reads to be %+v", node, want)
	}
}

// requireCompactedSnapshot fails unless the log begins after Raft's newest snapshot, and
// returns the state in that.
func requireCompactedSnapshot(t *testing.T, dataDir string) io.ReadCloser {
	t.Helper()
	taken, err := raft.NewFileSnapshotStore(dataDir, snapshotsRetained, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	list, err := taken.List()
	if err != nil || len(list) == 0 {
		t.Fatalf("Raft has the snapshots %v, %v", list, err)
	}
	s := openTestStore(t, dataDir)
	defer s.Close()
	if first, err := s.FirstIndex(); err != nil || first != 0 && first <= list[0].Index {
		t.Errorf("the log begins with %d, %v, and the snapshot has everything up to %d", first, err, list[0].Index)
	}
	_, content, err := taken.Open(list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return content
}
