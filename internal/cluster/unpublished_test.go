package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/formats"
)

// collectNames returns a function that ends the stream and returns the objects of its
// audit entries.
func collectNames(stream *events.Stream) (names func() []string) {
	var got []string
	stream.Consume("test", func(events.Event) bool { return true }, func(e events.Event) { got = append(got, e.(audit.Entry).Object.Name) })
	return func() []string {
		stream.Close(time.Minute)
		return got
	}
}

func TestChangesArePublishedOnceTheyAreRecorded(t *testing.T) {
	t.Parallel()
	state := newState()
	state.events.before = 1
	names := collectNames(state.events.stream)
	for i, writer := range []string{"before", "first", "second", "unrecorded"} {
		state.Apply(loginEntry(uint64(i+1), 1, writer))
	}
	for _, recorded := range []uint64{1, 2, 2, 3} {
		state.events.publish(recorded)
	}
	if got, want := names(), []string{"first", "second"}; !slices.Equal(got, want) {
		t.Errorf("published %q, want %q", got, want)
	}
}

func TestOnlyChangesAfterTheRecordedOneArePublishedAfterARestart(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	run := func() []string {
		t.Helper()
		node := open(t, dataDir, 1)
		defer node.Close()
		names := collectNames(node.state.events.stream)
		if err := node.WaitUntilReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := node.RecordLogin(origin); err != nil {
			t.Fatal(err)
		}
		return names()
	}
	if got, want := run(), []string{origin.Writer.Name}; !slices.Equal(got, want) {
		t.Errorf("the first start published %q, want %q", got, want)
	}

	// A follower can stop with changes on disk that it does not know to be committed.
	s := openTestStore(t, dataDir)
	last, err := s.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.StoreLogs([]*raft.Log{loginEntry(last+1, 2, "third"), loginEntry(last+2, 2, "fourth")}), s.Close()); err != nil {
		t.Fatal(err)
	}
	if got, want := run(), []string{"third", "fourth", origin.Writer.Name}; !slices.Equal(got, want) {
		t.Errorf("the second start published %q, want %q", got, want)
	}

	// Versions before ADR 0023 recorded nothing, but had published what is on disk.
	s = openTestStore(t, dataDir)
	if err := errors.Join(s.BoltStore.SetUint64(committedKey, 0), s.Close()); err != nil {
		t.Fatal(err)
	}
	if got, want := run(), []string{origin.Writer.Name}; !slices.Equal(got, want) {
		t.Errorf("a start without a recorded change published %q, want %q", got, want)
	}
}

// Raft counts a change as applied before the state has it.
func TestOnlyWhatTheStateHasIsRecorded(t *testing.T) {
	t.Parallel()
	node := openLeader(t)
	if err := node.RecordLogin(origin); err != nil {
		t.Fatal(err)
	}
	before := node.lastApplied()
	// The state has to wait for this to finish the change.
	node.state.events.mu.Lock()
	future := node.raft.Apply(loginEntry(0, 0, "tool").Data, applyTimeout)
	for start := time.Now(); node.raft.AppliedIndex() <= before && time.Since(start) < 10*time.Second; time.Sleep(time.Millisecond) {
	}
	handedOver, meanwhile := node.raft.AppliedIndex(), node.lastApplied()
	node.state.events.mu.Unlock()
	if handedOver <= before || meanwhile != before {
		t.Errorf("while the state applies change %d, the last one is %d, want %d", handedOver, meanwhile, before)
	}
	if err := future.Error(); err != nil {
		t.Fatal(err)
	}
	if got := node.lastApplied(); got != future.Index() {
		t.Errorf("the last change is %d, want %d", got, future.Index())
	}
}

func TestWaitingForANodeThatCannotLoadCanBeCancelled(t *testing.T) {
	t.Parallel()
	node := open(t, t.TempDir(), 1)
	defer node.Close()
	eventually(t, "the node leads", func() bool { return node.raft.State() == raft.Leader })
	// The state is stuck in a change, so Raft's barrier has no end.
	node.state.progress.mu.Lock()
	future := node.raft.Apply(loginEntry(0, 0, "tool").Data, applyTimeout)
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	loaded := make(chan error, 1)
	go func() { loaded <- node.WaitUntilReady(ctx) }()
	select {
	case err := <-loaded:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting gives %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the wait goes on after its context has ended")
	}
	node.state.progress.mu.Unlock()
	if err := future.Error(); err != nil {
		t.Error(err)
	}
}

func TestChangeIsPublishedOnlyOnceItsCommitIsRecorded(t *testing.T) {
	t.Parallel()
	node, logged := openLogged(t, t.TempDir(), formats.Newest)
	defer node.Close()
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 10)
	node.state.events.stream.Consume("test", func(events.Event) bool { return true }, func(e events.Event) { got <- e.(audit.Entry).Object.Name })
	requireNone := func(when string) {
		t.Helper()
		select {
		case name := <-got:
			t.Errorf("%s, %q is published", when, name)
		case <-time.After(100 * time.Millisecond):
		}
	}
	var works atomic.Bool
	node.store.saving.Lock()
	write := node.store.writeCommitted
	node.store.writeCommitted = func(index uint64) error {
		if !works.Load() {
			return errNoRoom
		}
		return write(index)
	}
	node.store.saving.Unlock()
	for range 2 {
		if err := node.RecordLogin(origin); err != nil {
			t.Fatal(err)
		}
	}
	requireNone("while the commit cannot be recorded")
	if count := strings.Count(logged.String(), "could not record which changes are committed"); count != 1 {
		t.Errorf("the failure is logged %d times", count)
	}
	works.Store(true)
	node.saveCommitted()
	node.saveCommitted()
	for range 2 {
		select {
		case <-got:
		case <-time.After(10 * time.Second):
			t.Fatal("a change is not published once its commit is recorded")
		}
	}
	requireNone("after both changes were")
}
