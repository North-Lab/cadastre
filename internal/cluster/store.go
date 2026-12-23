package cluster

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
	"golang.org/x/sys/unix"

	"github.com/North-Lab/cadastre/internal/nodes"
)

// minFree stays free for what a node must still write when it takes no more changes,
// such as the term of an election.
const minFree = 16 << 20

// These are Raft's own keys, which it does not export.
const (
	termKey          = "CurrentTerm"
	voteTermKey      = "LastVoteTerm"
	voteCandidateKey = "LastVoteCand"
)

var committedKey = []byte("cadastre-committed")

var errNoRoom = fmt.Errorf("%w: the disk with data_dir has less than %d MiB free, so this node takes no changes", ErrUnavailable, minFree>>20)

// store is Raft's log and what Raft must remember. It refuses to promise anything
// to the other nodes, which is to keep an entry or to have voted, while the disk is
// too full to go on.
type store struct {
	*raftboltdb.BoltStore
	dataDir string
	log     *slog.Logger
	// free returns how much room the disk has.
	free func(dir string) (uint64, error)
	mu   sync.Mutex
	// unsavedTerm is 0 unless the disk had no room for the term.
	unsavedTerm uint64
	// truncated is set from the removal of the log's end until something takes its place.
	truncated bool
	// cachedServers is nil until somebody asks for it, and after the log changed.
	cachedServers *serverLists

	saving    sync.Mutex
	committed uint64
	// writeCommitted puts the last committed entry on disk.
	writeCommitted func(index uint64) error

	needing sync.Mutex
	// needed is the format that a version has to read to start on this disk.
	needed nodes.Format
	// formatNeeded is called when the disk needs a newer format, and before the log gets the
	// first entry in it. It can be nil.
	formatNeeded func(number int)
}

func openStore(dataDir string, log *slog.Logger) (*store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	bolt, err := raftboltdb.New(raftboltdb.Options{
		Path:                    filepath.Join(dataDir, "raft.db"),
		BoltOptions:             &bbolt.Options{Timeout: lockTimeout},
		MsgpackUseNewTimeFormat: true,
	})
	if errors.Is(err, bbolterrors.ErrTimeout) {
		return nil, fmt.Errorf("%s is in use by another process", dataDir)
	}
	if err != nil {
		return nil, err
	}
	s := &store{BoltStore: bolt, dataDir: dataDir, log: log, free: freeSpace}
	if s.committed, err = s.GetUint64(committedKey); err != nil && !errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return nil, errors.Join(err, bolt.Close())
	}
	s.writeCommitted = func(index uint64) error { return s.BoltStore.SetUint64(committedKey, index) }
	s.needed = nodes.First
	if err := s.readJSON(neededKey, &s.needed); err != nil {
		return nil, errors.Join(err, bolt.Close())
	}
	return s, nil
}

func freeSpace(dir string) (uint64, error) {
	var disk unix.Statfs_t
	if err := unix.Statfs(dir, &disk); err != nil {
		return 0, err
	}
	if disk.Blocks == 0 {
		// Some file systems without a limit say nothing about their size.
		return minFree, nil
	}
	return uint64(disk.Bavail) * uint64(disk.Bsize), nil
}

func (s *store) checkRoom() error {
	free, err := s.free(s.dataDir)
	if err != nil {
		return err
	}
	if free < minFree {
		return errNoRoom
	}
	return nil
}

// checkPromise returns an error if this node may not promise anything now. A promise
// in a term that is not on disk could be broken after a restart.
func (s *store) checkPromise() error {
	if err := s.saveTerm(); err != nil {
		return err
	}
	return s.checkRoom()
}

func (s *store) saveTerm() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsavedTerm != 0 {
		if err := s.BoltStore.SetUint64([]byte(termKey), s.unsavedTerm); err != nil {
			return err
		}
		s.unsavedTerm = 0
	}
	return nil
}

// SetUint64 keeps a term in memory if it cannot be written, because Raft would panic
// and take this node's answers with it. Until it is written, checkPromise fails.
func (s *store) SetUint64(key []byte, value uint64) error {
	switch string(key) {
	case termKey:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.unsavedTerm = 0
		if err := s.BoltStore.SetUint64(key, value); err != nil {
			s.log.Error("the term of an election could not be saved, so this node does not vote or take changes until it can be", "error", err)
			s.unsavedTerm = value
		}
		return nil
	case voteTermKey:
		if err := s.checkPromise(); err != nil {
			return err
		}
	}
	return s.BoltStore.SetUint64(key, value)
}

func (s *store) Set(key, value []byte) error {
	if string(key) == voteCandidateKey {
		if err := s.checkPromise(); err != nil {
			return err
		}
	}
	return s.BoltStore.Set(key, value)
}

// forgetUnfinishedStart makes the store empty again if the node was stopped while it
// created its cluster. Raft then writes its first term before the first entry, and
// takes a store that has only the term for one in use. This is not for a node that
// joined, which may have promised something in that term.
func (s *store) forgetUnfinishedStart(snapshots raft.SnapshotStore) error {
	term, err := s.GetUint64([]byte(termKey))
	if errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	last, err := s.LastIndex()
	if err != nil {
		return err
	}
	taken, err := snapshots.List()
	if err != nil || term != 1 || last != 0 || len(taken) > 0 {
		return err
	}
	return s.BoltStore.SetUint64([]byte(termKey), 0)
}

func (s *store) StoreLog(entry *raft.Log) error { return s.StoreLogs([]*raft.Log{entry}) }

func (s *store) StoreLogs(entries []*raft.Log) error {
	if err := s.saveTerm(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.truncated {
		if err := s.checkRoom(); err != nil {
			return err
		}
	}
	if err := s.needFormatOf(entries); err != nil {
		return err
	}
	if slices.ContainsFunc(entries, isServers) {
		s.cachedServers = nil
	}
	if err := s.BoltStore.StoreLogs(entries); err != nil {
		return err
	}
	s.truncated = false
	return nil
}

// DeleteRange removes the end of the log only if there is room for what takes its
// place, and StoreLogs does not ask again then. Raft would go on as if the end were
// still there, and never catch up. Removing the start, after a snapshot, makes room.
func (s *store) DeleteRange(first, last uint64) error {
	end, err := s.LastIndex()
	if err != nil {
		return err
	}
	defer s.forgetServers()
	if last < end {
		return s.BoltStore.DeleteRange(first, last)
	}
	if err := s.checkPromise(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.BoltStore.DeleteRange(first, last); err != nil {
		return err
	}
	s.truncated = true
	return nil
}

// serverLists has the last list of servers in the log, and the one before it. Raft
// writes one only once the last is committed, so only the latest can be uncommitted.
type serverLists struct {
	index          uint64
	latest, before []raft.Server
}

func (s *store) forgetServers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cachedServers = nil
}

// latestServers takes what the log no longer has from the newest snapshot. Its index is
// 0 if the log has no list.
func (s *store) latestServers(snapshots raft.SnapshotStore) (serverLists, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedServers != nil {
		return *s.cachedServers, nil
	}
	first, err := s.FirstIndex()
	if err != nil {
		return serverLists{}, err
	}
	last, err := s.LastIndex()
	if err != nil {
		return serverLists{}, err
	}
	var found serverLists
	for index := last; index >= first && index > 0; index-- {
		var entry raft.Log
		if err := s.GetLog(index, &entry); errors.Is(err, raft.ErrLogNotFound) {
			break
		} else if err != nil {
			return serverLists{}, err
		}
		if !isServers(&entry) {
			continue
		}
		servers := raft.DecodeConfiguration(entry.Data).Servers
		if found.index > 0 {
			found.before = servers
			s.cachedServers = &found
			return found, nil
		}
		found.index, found.latest = index, servers
	}
	taken, err := snapshots.List()
	if err != nil {
		return serverLists{}, err
	}
	if found.index > 0 && len(taken) > 0 {
		found.before = taken[0].Configuration.Servers
	}
	s.cachedServers = &found
	return found, nil
}

// lastCommitted is 0 until this node has been ready once.
func (s *store) lastCommitted() uint64 {
	s.saving.Lock()
	defer s.saving.Unlock()
	return s.committed
}

// saveCommitted records the latest committed entry on disk. It takes a function, so
// that one write serves everyone who waited for the one before. Being a write of its
// own is safe: an entry is on disk before it can be committed, and never removed from
// the end of the log after that.
func (s *store) saveCommitted(latest func() uint64) error {
	wanted := latest()
	s.saving.Lock()
	defer s.saving.Unlock()
	if wanted <= s.committed {
		return nil
	}
	wanted = latest()
	if err := s.writeCommitted(wanted); err != nil {
		return err
	}
	s.committed = wanted
	return nil
}
