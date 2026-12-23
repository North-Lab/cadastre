package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/snapshots"
)

const (
	snapshotRetry = time.Minute
	// snapshotGood is for how long a snapshot counts as one from just before the start, if
	// that could not be written at once.
	snapshotGood = 10 * time.Minute
)

// FormatStatus is which format the cluster uses, and what the next one waits for.
type FormatStatus struct {
	InUse nodes.Format
	// Waits is empty while no node can read a newer format than the one in use.
	Waits string
}

// stateBefore is a copy of the state from just before a format started.
type stateBefore struct {
	state snapshot
	at    time.Time
}

// formatStart is how far this node has come with starting the next format.
type formatStart struct {
	// copies has room for one, until FollowFormats writes it.
	copies chan stateBefore

	mu sync.Mutex
	// waits is why this node does not start it, as long as it leads.
	waits string
	// logged is the last reason in the log.
	logged string
}

// preparation is what FollowFormats remembers from one look to the next while this node
// leads and could start a format.
type preparation struct {
	// settledSince is zero unless every node works and can read the next format.
	settledSince time.Time
	retryAt      time.Time
	taken        snapshots.Snapshot
}

// useFormats finds out whether this version can start on what is on the disk, before
// anything reads that.
func (n *Node) useFormats(version string) error {
	newest := n.state.newest
	if err := n.store.checkFormat(newest); err != nil {
		return err
	}
	own, err := n.store.ownVersion(newest, version)
	if err != nil {
		return err
	}
	n.version.Store(&own)
	n.store.formatNeeded = func(number int) {
		if n.link != nil {
			n.link.UseFormats(number, newest)
		}
	}
	n.store.formatNeeded(n.store.needed.Number)
	n.state.formatChanged = n.formatChanged
	return nil
}

// formatChanged runs before the state applies anything later. It keeps a copy of the state
// only the first time, and not when the log is read again after a restart.
func (n *Node) formatChanged(before *snapshot, at time.Time) {
	inUse := n.state.nodes.Format()
	isNew, err := n.store.need(inUse)
	if err != nil {
		n.log.Error("the node could not record that its disk needs a newer format", "format", inUse.Number, "error", err)
		if before != nil {
			n.logNoStateBefore(err)
		}
	}
	if before == nil || !isNew {
		return
	}
	select {
	case n.starting.copies <- stateBefore{*before, at}:
	default:
		n.logNoStateBefore(errors.New("the one from before the last new format is not written yet"))
	}
}

func (n *Node) logNoStateBefore(err error) {
	n.log.Error("the state from before the new format could not be written, but the node that led has a snapshot from just before", "error", err)
}

// hearVersion makes the cluster know what a node said about its version. Only the leader
// can do this. Afterwards every change that is needed for it is applied here.
func (n *Node) hearVersion(from link.Identity, said nodes.Reads) error {
	known, ok := n.state.nodes.Roster().Numbered(from.Number)
	if !ok || known.ID != from.ID {
		return ErrRemoved
	}
	if known.Reads == said {
		return nil
	}
	change := nodes.Change{Operation: nodes.SayVersion, Node: &nodes.Node{ID: from.ID, Number: from.Number, Reads: said}}
	// In the log, a request that says nothing would stop every node.
	if err := change.Check(); err != nil {
		return err
	}
	// Whoever is refused can ask again and again, which must not fill the log. Where the
	// change is applied, both are checked again, because the format can start in between.
	if err := n.state.nodes.Format().Check(said.Format); err != nil {
		return err
	}
	if err := known.CheckNewer(said); err != nil {
		return err
	}
	made, err := n.newProposal(logEntry{Origin: n.ownOrigin(from.ID), Time: n.now().UTC(), Nodes: &change})
	if err != nil {
		return err
	}
	applied, err := n.proposeAsLeader(made)
	if err != nil {
		return err
	}
	return applied.err
}

// ownOrigin is for what a node does by itself.
func (n *Node) ownOrigin(id string) audit.Origin {
	return audit.Origin{Writer: owners.Owner{Kind: owners.Node, Name: id}, Route: audit.Cluster}
}

// sayVersion is what a leader does in place of attending.
func (n *Node) sayVersion() error {
	if err := n.state.nodes.Format().Check(n.state.newest); err != nil {
		return err
	}
	n.rosterLock.Lock()
	roster := n.roster
	n.rosterLock.Unlock()
	if roster == nil {
		return nil
	}
	return n.hearVersion(link.Identity{ID: string(n.id), Number: roster.Self}, *n.version.Load())
}

// countOn is for a data directory that was put back to an earlier time, which has a count
// that the cluster has heard already.
func (n *Node) countOn() error {
	own, err := n.store.countOn(*n.version.Load())
	if err == nil {
		n.version.Store(&own)
	}
	return err
}

func (n *Node) formatStatus() FormatStatus {
	status := FormatStatus{InUse: n.state.nodes.Format()}
	next := status.InUse.Number + 1
	reason, canStart := n.whoCannotRead(next)
	switch {
	case !canStart:
		status.Waits = reason
	case n.raft.State() == raft.Leader:
		n.starting.mu.Lock()
		status.Waits = n.starting.waits
		n.starting.mu.Unlock()
	default:
		status.Waits = fmt.Sprintf("every node can read format %d; the leader decides when it starts, so ask that one", next)
	}
	return status
}

// whoCannotRead gives no reason if no node can read the format.
func (n *Node) whoCannotRead(format int) (reason string, everyoneCan bool) {
	roster := n.state.nodes.Roster()
	if roster.IsZero() {
		return "", n.state.newest >= format
	}
	behind := roster.CannotRead(format)
	switch len(behind) {
	case 0:
		return "", true
	case len(roster.Nodes):
		return "", false
	}
	return fmt.Sprintf("these nodes cannot read format %d yet: %s", format, strings.Join(behind, ", ")), false
}

// FollowFormats starts the next format when this node leads and every node can read it. It
// also writes the state from just before a start, whoever led. It returns when the context
// ends.
func (n *Node) FollowFormats(ctx context.Context, keeper *snapshots.Keeper) {
	ticker := time.NewTicker(n.poll)
	defer ticker.Stop()
	var prepared preparation
	for {
		n.considerStart(ctx, keeper, &prepared)
		select {
		case <-ticker.C:
		case before := <-n.starting.copies:
			n.keepStateBefore(before, keeper)
		case <-ctx.Done():
			return
		}
	}
}

func (n *Node) keepStateBefore(before stateBefore, keeper *snapshots.Keeper) {
	if keeper.Directory == "" {
		return
	}
	if _, err := keeper.TakeOf(before.state.writeFile, before.at); err != nil {
		n.logNoStateBefore(err)
	}
}

func (n *Node) considerStart(ctx context.Context, keeper *snapshots.Keeper, prepared *preparation) {
	next := n.state.nodes.Format().Number + 1
	_, everyoneCan := n.whoCannotRead(next)
	if !everyoneCan || n.raft.State() != raft.Leader || !n.caughtUp.Load() || n.state.unreadable() != nil {
		*prepared = preparation{}
		n.starting.waitForNothing()
		return
	}
	if missing := n.notWorking(ctx); len(missing) > 0 {
		*prepared = preparation{}
		n.waitWith(slog.LevelInfo, fmt.Sprintf("format %d waits until these nodes work: %s", next, strings.Join(missing, ", ")))
		return
	}
	now := time.Now()
	if prepared.settledSince.IsZero() {
		prepared.settledSince = now
	}
	if startsAt := prepared.settledSince.Add(n.settle); now.Before(startsAt) {
		n.waitWith(slog.LevelInfo, fmt.Sprintf("format %d starts at %s if every node goes on working until then; before that, a node can still go back to the version before", next, startsAt.UTC().Format(time.RFC3339)))
		return
	}
	if n.takeSnapshotBefore(next, keeper, prepared) {
		n.start(next, prepared)
	}
}

// takeSnapshotBefore reports whether there is a snapshot from just before the start.
func (n *Node) takeSnapshotBefore(next int, keeper *snapshots.Keeper, prepared *preparation) bool {
	now := time.Now()
	switch {
	case keeper.Directory == "":
		n.waitWith(slog.LevelWarn, fmt.Sprintf("format %d waits for a snapshot from before it, because the bootstrap file of this node, which leads, has no snapshots.directory", next))
		return false
	case now.Before(prepared.retryAt):
		return false
	case prepared.taken.Name != "" && now.Sub(prepared.taken.TakenAt) <= snapshotGood:
		return true
	}
	taken, err := keeper.Take()
	if err != nil {
		prepared.retryAt = now.Add(n.retry)
		n.waitWith(slog.LevelWarn, fmt.Sprintf("format %d waits because the snapshot before it failed: %v", next, err))
		return false
	}
	prepared.taken = taken
	return true
}

func (n *Node) start(next int, prepared *preparation) {
	change := nodes.Change{Operation: nodes.StartFormat, Format: &nodes.Format{Number: next, Snapshot: prepared.taken.Name, NodeID: string(n.id)}}
	_, err := n.commitWith(logEntry{Origin: n.ownOrigin(string(n.id)), Nodes: &change}, n.proposeAsLeader)
	switch {
	case err == nil:
		*prepared = preparation{}
		n.starting.waitForNothing()
	case errors.As(err, new(*problem.Problem)):
		*prepared = preparation{}
		n.waitWith(slog.LevelWarn, fmt.Sprintf("format %d did not start: %v", next, err))
	default:
		n.waitWith(slog.LevelWarn, fmt.Sprintf("format %d could not start yet: %v", next, err))
	}
}

func (s *formatStart) waitForNothing() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = ""
}

// waitWith logs each reason once.
func (n *Node) waitWith(level slog.Level, reason string) {
	s := &n.starting
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = reason
	if reason == s.logged {
		return
	}
	s.logged = reason
	n.log.Log(context.Background(), level, "a new format waits", "reason", reason)
}

// notWorking returns the nodes on the roster that cannot be reached, have no room, or have
// not caught up with the cluster since they started. This node has caught up.
func (n *Node) notWorking(ctx context.Context) (ids []string) {
	if n.store.checkRoom() != nil {
		ids = append(ids, string(n.id))
	}
	servers := n.servers()
	var mu sync.Mutex
	var pings sync.WaitGroup
	for _, node := range n.state.nodes.Roster().Nodes {
		if node.ID == string(n.id) {
			continue
		}
		pings.Go(func() {
			if i := slices.IndexFunc(servers, func(s raft.Server) bool { return string(s.ID) == node.ID }); i >= 0 {
				if answer, err := n.ping(ctx, string(servers[i].Address)); err == nil && answer.CaughtUp {
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			ids = append(ids, node.ID)
		})
	}
	pings.Wait()
	slices.Sort(ids)
	return ids
}
