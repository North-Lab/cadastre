// Package snapshots keeps snapshots of the replicated state as files in a directory of
// this node. It takes them on request and on a schedule.
package snapshots

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
)

const (
	checkInterval = 10 * time.Second
	retryDelay    = 5 * time.Minute
)

// Kind says whether the schedule took a snapshot. One that is Requested was asked for, or
// taken by the cluster before a new format. It is an open set.
type Kind string

const (
	Requested Kind = "requested"
	Scheduled Kind = "scheduled"
)

const timeForm = "20060102T150405.000Z"

// nameForm is what follows the node's ID in the name of a file.
var nameForm = regexp.MustCompile(`^(\d{8}T\d{6}\.\d{3}Z)-([a-z-]+)\.snapshot$`)

// Snapshot is one file in the directory.
type Snapshot struct {
	Name    string
	TakenAt time.Time
	Kind    Kind
	// Size is in bytes.
	Size int64
}

// Source is where the state comes from.
type Source interface {
	// WriteSnapshot writes the state of one moment as one line.
	WriteSnapshot(to io.Writer) error
}

type Options struct {
	// Directory is empty for a node that keeps no snapshots.
	Directory string
	NodeID    string
	Version   string
	Source    Source
	Log       *slog.Logger
}

// Keeper is safe for concurrent use.
type Keeper struct {
	Options

	// taking is held while a snapshot is written, because all use one temporary file.
	taking sync.Mutex

	mu      sync.Mutex
	status  Status
	retryAt time.Time
}

func New(options Options) *Keeper { return &Keeper{Options: options} }

// ErrNoDirectory means that the bootstrap file does not say where to put snapshots.
var ErrNoDirectory = problem.New(problem.Conflict, "", "this node keeps no snapshots, because its bootstrap file has no snapshots.directory")

// Take takes a snapshot now. No schedule ever deletes it.
func (k *Keeper) Take() (Snapshot, error) { return k.take(Requested) }

// TakeOf is Take for a state from an earlier moment. The function writes it as a Source
// does.
func (k *Keeper) TakeOf(write func(to io.Writer) error, at time.Time) (Snapshot, error) {
	return k.takeOf(Requested, write, at)
}

func (k *Keeper) take(kind Kind) (Snapshot, error) {
	return k.takeOf(kind, k.Source.WriteSnapshot, time.Time{})
}

// takeOf writes a state from an earlier moment, or from now if that is zero.
func (k *Keeper) takeOf(kind Kind, state func(to io.Writer) error, at time.Time) (Snapshot, error) {
	if k.Directory == "" {
		return Snapshot{}, ErrNoDirectory
	}
	k.taking.Lock()
	defer k.taking.Unlock()
	if err := os.MkdirAll(k.Directory, 0o700); err != nil {
		return Snapshot{}, err
	}
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC().Truncate(time.Millisecond)
	taken := Snapshot{Name: k.prefix() + at.Format(timeForm) + "-" + string(kind) + ".snapshot", TakenAt: at, Kind: kind}
	size, err := k.writeFile(taken, state)
	if err != nil {
		return Snapshot{}, err
	}
	taken.Size = size
	k.Log.Info("a snapshot was taken", "snapshot", taken.Name, "bytes", size)
	return taken, nil
}

func (k *Keeper) prefix() string { return "cadastre-" + k.NodeID + "-" }

// writeFile gives the file its name only once it is whole and on disk.
func (k *Keeper) writeFile(s Snapshot, state func(to io.Writer) error) (size int64, err error) {
	// One name for all, so that what a crash leaves is replaced by the next snapshot.
	temporary := filepath.Join(k.Directory, "."+k.prefix()+"unfinished")
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			os.Remove(temporary)
		}
	}()
	err = write(file, Header{format, k.Version, k.NodeID, s.TakenAt}, state)
	if err == nil {
		err = file.Sync()
	}
	info, statErr := file.Stat()
	if err := errors.Join(err, statErr, file.Close()); err != nil {
		return 0, err
	}
	if err := os.Rename(temporary, filepath.Join(k.Directory, s.Name)); err != nil {
		return 0, err
	}
	return info.Size(), syncDirectory(k.Directory)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

// List returns the snapshots of this node in its directory, latest first. It goes by
// their names, so a renamed file is not one of them and is never deleted.
func (k *Keeper) List() ([]Snapshot, error) {
	if k.Directory == "" {
		return nil, nil
	}
	files, err := os.ReadDir(k.Directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []Snapshot
	for _, file := range files {
		rest, ours := strings.CutPrefix(file.Name(), k.prefix())
		parts := nameForm.FindStringSubmatch(rest)
		if !ours || parts == nil {
			continue
		}
		at, err := time.Parse(timeForm, parts[1])
		if err != nil {
			continue
		}
		info, err := file.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = append(found, Snapshot{file.Name(), at, Kind(parts[2]), info.Size()})
	}
	slices.SortFunc(found, func(a, b Snapshot) int {
		return cmp.Or(b.TakenAt.Compare(a.TakenAt), strings.Compare(a.Name, b.Name))
	})
	return found, nil
}

// Status says how the schedule goes.
type Status struct {
	// LastError says why the last scheduled snapshot failed. It is empty if that did not.
	LastError string
	// LatestScheduled is zero while there is no scheduled snapshot.
	LatestScheduled time.Time
}

// Status does not touch the directory, which can be on a disk that hangs.
func (k *Keeper) Status() Status {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.status
}

// Run takes the scheduled snapshots until the context ends.
func (k *Keeper) Run(ctx context.Context, schedule func() settings.SnapshotSchedule) {
	if k.Directory == "" {
		k.Log.Warn("this node takes no snapshots, because its bootstrap file has no snapshots.directory")
		return
	}
	k.Log.Info("following the snapshot schedule", "directory", k.Directory)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		k.follow(schedule())
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// follow takes a scheduled snapshot if it is time for one.
func (k *Keeper) follow(schedule settings.SnapshotSchedule) {
	if schedule.Interval() == 0 {
		k.report(nil)
		return
	}
	now := time.Now()
	k.mu.Lock()
	waiting := now.Before(k.retryAt)
	k.mu.Unlock()
	if waiting {
		return
	}
	earlier, err := k.scheduled()
	if err != nil {
		k.report(err)
		return
	}
	// The clock was wrong for one from the future. Waiting for that time could take
	// years, and one that counted as kept would push out a good one.
	earlier = slices.DeleteFunc(earlier, func(s Snapshot) bool { return s.TakenAt.After(now) })
	var latest time.Time
	if len(earlier) > 0 {
		latest = earlier[0].TakenAt
	}
	k.setLatest(latest)
	if !latest.IsZero() && now.Sub(latest) < schedule.Interval() {
		k.report(nil)
		return
	}
	taken, err := k.take(Scheduled)
	k.report(err)
	if err == nil {
		k.setLatest(taken.TakenAt)
		k.prune(earlier, schedule.Keep-1)
	}
}

func (k *Keeper) scheduled() ([]Snapshot, error) {
	all, err := k.List()
	return slices.DeleteFunc(all, func(s Snapshot) bool { return s.Kind != Scheduled }), err
}

func (k *Keeper) setLatest(at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.status.LatestScheduled = at
}

func (k *Keeper) report(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.status.LastError, k.retryAt = "", time.Time{}
	if err != nil {
		k.status.LastError, k.retryAt = err.Error(), time.Now().Add(retryDelay)
		k.Log.Error("a scheduled snapshot failed", "error", err, "next_try", k.retryAt.UTC())
	}
}

// prune deletes all but the latest of the earlier scheduled snapshots.
func (k *Keeper) prune(earlier []Snapshot, keep int) {
	if len(earlier) <= keep {
		return
	}
	for _, old := range earlier[keep:] {
		if err := os.Remove(filepath.Join(k.Directory, old.Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			k.Log.Warn("an old snapshot could not be deleted", "snapshot", old.Name, "error", err)
		}
	}
}
