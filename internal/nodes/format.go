package nodes

import (
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/problem"
)

// Reads is what a node says about its version. Its form can never change, because a node
// of any version must be able to read it.
type Reads struct {
	// Format is the newest that the node can read.
	Format int `json:"format"`
	// Version is only for people.
	Version string `json:"version,omitempty"`
	// Count rises on the node's own disk each time that it starts with another Format or
	// Version, so that what a node said before is known as old.
	Count uint64 `json:"count"`
}

// Format is the form of everything that nodes share: the log, snapshots, and requests
// between nodes. Its own form can never change either.
type Format struct {
	Number int `json:"number"`
	// Snapshot is the file that NodeID wrote just before the format started. Both are
	// empty if the cluster began with this format.
	Snapshot string `json:"snapshot,omitempty"`
	NodeID   string `json:"node_id,omitempty"`
}

// First is what a cluster uses that has never started another format.
var First = Format{Number: 1}

// CheckReadable refuses a version that reads formats up to the newest one, unless it can
// read this format.
func (f Format) CheckReadable(newest int) error {
	if newest >= f.Number {
		return nil
	}
	reason := fmt.Sprintf("this version of Cadastre is too old: the cluster uses format %d, and this version reads only formats up to %d; install a newer version that reads format %d", f.Number, newest, f.Number)
	if f.Snapshot != "" {
		reason += fmt.Sprintf(". To go back to this version, restore the snapshot %s, which %s took before format %d started, with an empty data_dir", f.Snapshot, f.NodeID, f.Number)
	}
	return wrongFormat(reason)
}

// Check refuses it unless it can take part in a cluster that uses this format. It writes
// only its newest and the one before.
func (f Format) Check(newest int) error {
	if err := f.CheckReadable(newest); err != nil || newest <= f.Number+1 {
		return err
	}
	return wrongFormat(fmt.Sprintf("this version of Cadastre is too new: the cluster uses format %d, and this version takes part only in one that uses %d or %d; first install a version on every node, this one too, that reads formats up to %d, and wait until that one has started. "+
		"If every node has such a version already, the usual cause is that the leader has no snapshots.directory: format in /v1/status says why it waits", f.Number, newest-1, newest, f.Number+1))
}

func wrongFormat(reason string) error {
	return &problem.Problem{Kind: problem.Conflict, Type: problem.WrongFormat, Reason: reason}
}

// Format returns the one that the cluster uses.
func (s *Store) Format() Format {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.format
}

// CannotRead returns the nodes that have not said that they can read a format.
func (r Roster) CannotRead(format int) (ids []string) {
	for _, node := range r.Nodes {
		if node.Reads.Format < format {
			ids = append(ids, node.ID)
		}
	}
	return ids
}

// CheckNewer refuses what the node said before the last thing that the cluster knows.
func (n Node) CheckNewer(said Reads) error {
	if said.Count > n.Reads.Count {
		return nil
	}
	return &problem.Problem{Kind: problem.Conflict, Type: problem.OldCount, Reason: fmt.Sprintf("the node %q has said something newer about its version", n.ID)}
}

func (s *Store) hear(from Node) error {
	i := slices.IndexFunc(s.roster.Nodes, func(n Node) bool { return n.ID == from.ID && n.Number == from.Number })
	if i < 0 {
		return NotFound(from.ID)
	}
	if err := s.roster.Nodes[i].CheckNewer(from.Reads); err != nil {
		return err
	}
	if err := s.format.Check(from.Reads.Format); err != nil {
		return err
	}
	s.roster.Nodes = slices.Clone(s.roster.Nodes)
	s.roster.Nodes[i].Reads = from.Reads
	return nil
}

func (s *Store) startFormat(next Format) error {
	if next.Number != s.format.Number+1 {
		return problem.New(problem.Conflict, "", fmt.Sprintf("format %d cannot start in a cluster that uses format %d", next.Number, s.format.Number))
	}
	if behind := s.roster.CannotRead(next.Number); len(behind) > 0 {
		return problem.New(problem.Conflict, "", fmt.Sprintf("these nodes cannot read format %d: %s", next.Number, strings.Join(behind, ", ")))
	}
	s.format = next
	return nil
}
