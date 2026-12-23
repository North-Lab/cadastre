package cluster

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

type answering struct {
	raftTransport
	answers map[raft.ServerID]func(*raft.AppendEntriesResponse) error
}

func (a answering) AppendEntries(id raft.ServerID, _ raft.ServerAddress, _ *raft.AppendEntriesRequest, response *raft.AppendEntriesResponse) error {
	return a.answers[id](response)
}

type nullPipeline struct{ raft.AppendPipeline }

func (nullPipeline) Consumer() <-chan raft.AppendFuture { return nil }
func (nullPipeline) Close() error                       { return nil }

func (nullPipeline) AppendEntries(*raft.AppendEntriesRequest, *raft.AppendEntriesResponse) (raft.AppendFuture, error) {
	return nil, nil
}

func (a answering) AppendEntriesPipeline(raft.ServerID, raft.ServerAddress) (raft.AppendPipeline, error) {
	return nullPipeline{}, nil
}

func voters(ids ...raft.ServerID) (servers []raft.Server) {
	for _, id := range ids {
		servers = append(servers, raft.Server{ID: id, Address: raft.ServerAddress(id)})
	}
	return servers
}

func withLearner(servers []raft.Server, id raft.ServerID) []raft.Server {
	return append(servers, raft.Server{ID: id, Address: raft.ServerAddress(id), Suffrage: raft.Nonvoter})
}

func takes(r *raft.AppendEntriesResponse) error { r.Success = true; return nil }
func isFull(*raft.AppendEntriesResponse) error  { return nil }
func lacksEarlier(r *raft.AppendEntriesResponse) error {
	r.NoRetryBackoff = true
	return nil
}
func isGone(*raft.AppendEntriesResponse) error { return errors.New("no answer") }

func TestGuardHoldsBackAVoteOnlyWhileTheOthersAreEnough(t *testing.T) {
	t.Parallel()
	const index = 7
	two, three := withLearner(voters("a", "b"), "c"), voters("a", "b", "c")
	for name, test := range map[string]struct {
		latest, before []raft.Server
		// b is what node b does with an entry before c is asked.
		b         func(*raft.AppendEntriesResponse) error
		committed uint64
		to        raft.ServerID
		held      bool
	}{
		"the vote of c":                        {latest: three, before: two, b: takes, to: "c", held: true},
		"to one that had a vote":               {latest: three, before: two, b: takes, to: "b"},
		"once it is committed":                 {latest: three, before: two, b: takes, committed: index, to: "c"},
		"just after b gave no answer":          {latest: three, before: two, b: isGone, to: "c", held: true},
		"while the disk of b is full":          {latest: three, before: two, b: isFull, to: "c"},
		"while b lacks earlier entries":        {latest: three, before: two, b: lacksEarlier, to: "c", held: true},
		"without a list before it":             {latest: three, b: takes, to: "c", held: true},
		"to the second voter":                  {latest: voters("a", "c"), before: withLearner(voters("a"), "c"), b: takes, to: "c"},
		"another change":                       {latest: withLearner(three, "d"), before: three, b: takes, to: "c"},
		"that c is removed":                    {latest: voters("a", "b"), before: three, b: takes, to: "c", held: true},
		"that c is removed, once committed":    {latest: voters("a", "b"), before: three, b: takes, committed: index, to: "c", held: true},
		"that c is removed, to one that stays": {latest: voters("a", "b"), before: three, b: takes, to: "b"},
	} {
		transport := answering{answers: map[raft.ServerID]func(*raft.AppendEntriesResponse) error{"b": takes, "c": takes}}
		guard := newGuard(transport, "a", func() (serverLists, error) {
			return serverLists{index: index, latest: test.latest, before: test.before}, nil
		})
		send := func(to raft.ServerID, entries ...*raft.Log) error {
			return guard.AppendEntries(to, "", &raft.AppendEntriesRequest{Term: 3, LeaderCommitIndex: test.committed, Entries: entries}, &raft.AppendEntriesResponse{Term: 3})
		}
		list := &raft.Log{Index: index, Type: raft.LogConfiguration}
		transport.answers["b"] = test.b
		send("b", &raft.Log{Index: index - 1})
		transport.answers["b"] = takes
		if test.b(&raft.AppendEntriesResponse{}) == nil {
			// Also a node with a full disk answers a heartbeat.
			send("b")
		}
		if err := send(test.to, list); errors.Is(err, errHeldBack) != test.held {
			t.Errorf("%s: sending gives %v, want it held back: %t", name, err, test.held)
		}
		pipeline, err := guard.AppendEntriesPipeline(test.to, "")
		if err != nil {
			t.Fatal(err)
		}
		defer pipeline.Close()
		request := &raft.AppendEntriesRequest{Term: 3, LeaderCommitIndex: test.committed, Entries: []*raft.Log{list}}
		if _, err := pipeline.AppendEntries(request, nil); errors.Is(err, errHeldBack) != test.held {
			t.Errorf("%s: a pipeline gives %v, want it held back: %t", name, err, test.held)
		}
		older := &raft.Log{Index: index - 1, Type: raft.LogConfiguration}
		if err := send(test.to, older); err != nil {
			t.Errorf("%s: an older list of servers gives %v", name, err)
		}
		if err := send(test.to); err != nil {
			t.Errorf("%s: a heartbeat gives %v", name, err)
		}
	}
}

// A leader that was just elected has heard of nobody yet, and one whose disk hangs answers
// heartbeats.
func TestGuardGivesTheOthersTimeBeforeItTakesThemForGone(t *testing.T) {
	t.Parallel()
	transport := answering{answers: map[raft.ServerID]func(*raft.AppendEntriesResponse) error{"b": isGone, "c": takes}}
	guard := newGuard(transport, "a", func() (serverLists, error) {
		return serverLists{index: 7, latest: voters("a", "b", "c"), before: withLearner(voters("a", "b"), "c")}, nil
	})
	now := time.Now()
	guard.now = func() time.Time { return now }
	send := func(term uint64, to raft.ServerID, entries ...*raft.Log) error {
		return guard.AppendEntries(to, "", &raft.AppendEntriesRequest{Term: term, Entries: entries}, &raft.AppendEntriesResponse{Term: term})
	}
	vote := &raft.Log{Index: 7, Type: raft.LogConfiguration}
	require := func(when string, term uint64, held bool) {
		t.Helper()
		if err := send(term, "c", vote); errors.Is(err, errHeldBack) != held {
			t.Errorf("%s, sending the vote gives %v, want it held back: %t", when, err, held)
		}
	}
	require("at first", 3, true)
	now = now.Add(reachedFor)
	require("once b had time to answer", 3, false)
	require("in the next term", 4, true)

	transport.answers["b"] = takes
	for range 2 * storesWithin / reachedFor {
		now = now.Add(reachedFor)
		send(4, "b")
	}
	require("while b answers", 4, true)
	transport.answers["b"] = isGone
	send(4, "b", vote)
	transport.answers["b"] = takes
	send(4, "b")
	require("while b has not stored entries for a moment", 4, true)
	now = now.Add(storesWithin)
	send(4, "b")
	require("while b answers and stores nothing", 4, false)
	send(4, "b", vote)
	require("once b stores again", 4, true)
}

// Raft sends entries through a pipeline once a node has caught up, and heartbeats beside it.
func TestGuardNoticesAHangingDiskBehindAPipeline(t *testing.T) {
	t.Parallel()
	transport := answering{answers: map[raft.ServerID]func(*raft.AppendEntriesResponse) error{"b": takes, "c": takes}}
	guard := newGuard(transport, "a", func() (serverLists, error) {
		return serverLists{index: 7, latest: voters("a", "b", "c"), before: withLearner(voters("a", "b"), "c")}, nil
	})
	now := time.Now()
	guard.now = func() time.Time { return now }
	send := func(to raft.ServerID, entries ...*raft.Log) error {
		return guard.AppendEntries(to, "", &raft.AppendEntriesRequest{Term: 3, Entries: entries}, &raft.AppendEntriesResponse{Term: 3})
	}
	pipeline, err := guard.AppendEntriesPipeline("b", "")
	if err != nil {
		t.Fatal(err)
	}
	defer pipeline.Close()
	if _, err := pipeline.AppendEntries(&raft.AppendEntriesRequest{Term: 3, Entries: []*raft.Log{{Index: 6}}}, nil); err != nil {
		t.Fatal(err)
	}
	vote := &raft.Log{Index: 7, Type: raft.LogConfiguration}
	send("b")
	if err := send("c", vote); !errors.Is(err, errHeldBack) {
		t.Errorf("while b may still store the entries, sending the vote gives %v", err)
	}
	now = now.Add(storesWithin)
	send("b")
	if err := send("c", vote); errors.Is(err, errHeldBack) {
		t.Error("the vote is held back for a node that answers heartbeats and stores nothing")
	}
}

// Raft stops reading the answers of a pipeline after the first refusal. With two more
// requests under way, its own pipeline then blocks for ever.
func TestPipelineEndsAfterARefusal(t *testing.T) {
	t.Parallel()
	open := func() *raft.NetworkTransport {
		transport, err := raft.NewTCPTransport("127.0.0.1:0", nil, 3, transportTimeout, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { transport.Close() })
		return transport
	}
	from, to := open(), open()
	go func() {
		for {
			select {
			case request := <-to.Consumer():
				request.Respond(&raft.AppendEntriesResponse{}, nil)
			case <-t.Context().Done():
				return
			}
		}
	}()
	guard := newGuard(from, "a", func() (serverLists, error) { return serverLists{}, nil })
	pipeline, err := guard.AppendEntriesPipeline("b", to.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer pipeline.Close()
	ended := make(chan error, 1)
	go func() {
		for {
			request := &raft.AppendEntriesRequest{Term: 1, Entries: []*raft.Log{{Index: 1}}}
			if _, err := pipeline.AppendEntries(request, &raft.AppendEntriesResponse{}); err != nil {
				ended <- err
				return
			}
		}
	}()
	if answer := <-pipeline.Consumer(); answer.Response().Success {
		t.Error("the first answer is no refusal")
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("sending blocks after a refusal")
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.others["b"].takesEntries(guard.now(), guard.began) {
		t.Error("a node that refused entries counts as one that takes them")
	}
}

func TestStoreFindsTheLatestServers(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	s := openTestStore(t, dataDir)
	snapshots := raft.NewInmemSnapshotStore()
	list := func(index uint64, ids ...raft.ServerID) *raft.Log {
		return &raft.Log{Index: index, Type: raft.LogConfiguration, Data: raft.EncodeConfiguration(raft.Configuration{Servers: voters(ids...)})}
	}
	require := func(when string, index uint64, latest, before int) {
		t.Helper()
		found, err := s.latestServers(snapshots)
		if err != nil || found.index != index || len(found.latest) != latest || len(found.before) != before {
			t.Errorf("%s: %+v, %v, want index %d with %d servers after %d", when, found, err, index, latest, before)
		}
	}
	store := func(entries ...*raft.Log) {
		t.Helper()
		if err := s.StoreLogs(entries); err != nil {
			t.Fatal(err)
		}
	}
	require("an empty log", 0, 0, 0)
	store(list(1, "a"), &raft.Log{Index: 2})
	require("one list", 1, 1, 0)
	store(list(3, "a", "b"), &raft.Log{Index: 4})
	require("two lists", 3, 2, 1)
	store(list(5, "a", "b", "c"))
	require("three lists", 5, 3, 2)
	if err := s.DeleteRange(5, 5); err != nil {
		t.Fatal(err)
	}
	require("without the end", 3, 2, 1)
	_, transport := raft.NewInmemTransport("")
	sink, err := snapshots.Create(raft.SnapshotVersionMax, 2, 1, raft.Configuration{Servers: voters("a")}, 1, transport)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(sink.Close(), s.DeleteRange(1, 2)); err != nil {
		t.Fatal(err)
	}
	require("with the start in a snapshot", 3, 2, 1)
}
