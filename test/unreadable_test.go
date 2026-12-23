package test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestNodeStopsWhenItCannotReadACommittedChange(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	harness.Start(t, config).Stop()

	store, err := raftboltdb.New(raftboltdb.Options{Path: filepath.Join(config.Path("data"), "raft.db"), MsgpackUseNewTimeFormat: true})
	if err != nil {
		t.Fatal(err)
	}
	last, err := store.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	var previous raft.Log
	if err := store.GetLog(last, &previous); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreLog(&raft.Log{Index: last + 1, Term: previous.Term, Type: raft.LogCommand, Data: []byte(`{"leases":{}}`)}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
	if result.Code != 1 || !strings.Contains(result.Stderr, "cadastre: data_dir: this version of Cadastre cannot read the committed change") {
		t.Errorf("exit code %d: %s", result.Code, result.Stderr)
	}
}
