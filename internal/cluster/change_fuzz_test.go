package cluster

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/fuzztest"
)

// FuzzChangeFromAnotherNode applies what the leader puts in the log for another node.
// Every node applies it, so one that stops the state would stop the whole cluster.
func FuzzChangeFromAnotherNode(f *testing.F) {
	saved, err := os.ReadFile("testdata/log.jsonl")
	if err != nil {
		f.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(saved), []byte("\n"))
	for _, line := range lines {
		f.Add(line)
	}
	full := newState()
	for i, line := range lines {
		full.Apply(&raft.Log{Index: uint64(i + 1), Data: line})
	}
	held, err := json.Marshal(full.current())
	if err != nil {
		f.Fatal(err)
	}
	errors := fuzztest.NewErrors()
	restored := func(t *testing.T, from []byte) *replicatedState {
		t.Helper()
		state := newReplicatedState(events.NewStream(), errors.Log())
		if err := state.Restore(io.NopCloser(bytes.NewReader(from))); err != nil {
			t.Fatalf("the snapshot cannot be read: %v", err)
		}
		return state
	}
	f.Fuzz(func(t *testing.T, change []byte) {
		fuzztest.EndIfHung(t)
		if err := checkChangeForAnother(proposal{1, change}, 1); err != nil {
			return
		}
		state := restored(t, held)
		state.Apply(&raft.Log{Index: 1, Data: change})
		errors.Check(t)
		if err := state.unreadable(); err != nil {
			t.Fatalf("a change that the leader accepted stops the state: %v", err)
		}
		after, err := json.Marshal(state.current())
		if err != nil {
			t.Fatal(err)
		}
		again, err := json.Marshal(restored(t, after).current())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(after, again) {
			t.Errorf("the state is\n%s\nand after a restart\n%s", after, again)
		}
	})
}
