package snapshots

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/settings"
)

type source struct{ full atomic.Bool }

func (s *source) WriteSnapshot(to io.Writer) error {
	if _, err := io.WriteString(to, "{"); err != nil {
		return err
	}
	if s.full.Load() {
		return errors.New("the disk is full")
	}
	_, err := io.WriteString(to, "}\n")
	return err
}

// running is a keeper that follows its schedule by the fake clock of a synctest bubble.
type running struct {
	*Keeper
	from     *source
	schedule atomic.Pointer[settings.SnapshotSchedule]
	started  time.Time
}

func run(t *testing.T, directory string, intervalHours, keep int) *running {
	t.Helper()
	r := &running{from: &source{}, started: time.Now()}
	r.Keeper = New(Options{Directory: directory, NodeID: "n", Version: "v", Source: r.from, Log: slog.New(slog.DiscardHandler)})
	r.follows(intervalHours, keep)
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.Run(ctx, func() settings.SnapshotSchedule { return *r.schedule.Load() })
	}()
	t.Cleanup(func() {
		stop()
		<-ended
	})
	return r
}

func (r *running) follows(intervalHours, keep int) {
	r.schedule.Store(&settings.SnapshotSchedule{IntervalHours: intervalHours, Keep: keep})
}

// at waits until a moment after the start, and compares when the snapshots are from.
func (r *running) at(t *testing.T, after time.Duration, want ...time.Duration) {
	t.Helper()
	time.Sleep(time.Until(r.started.Add(after + time.Second)))
	synctest.Wait()
	got, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("after %s there are %+v, want %v", after, got, want)
	}
	for i, s := range got {
		if s.TakenAt.Sub(r.started) != want[i] {
			t.Errorf("after %s snapshot %d is from %s, want %s", after, i, s.TakenAt.Sub(r.started), want[i])
		}
	}
}

const h = time.Hour

func TestRunTakesSnapshotsForAsLongAsItRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := run(t, filepath.Join(t.TempDir(), "new"), 6, 2)
		k.at(t, 0, 0)
		k.at(t, 5*h, 0)
		k.at(t, 6*h, 6*h, 0)
		k.at(t, 12*h, 12*h, 6*h)
		for _, s := range must(k.List()) {
			if _, _, err := Read(filepath.Join(k.Directory, s.Name)); err != nil {
				t.Errorf("%s: %v", s.Name, err)
			}
		}

		k.from.full.Store(true)
		k.at(t, 18*h, 12*h, 6*h)
		if got := k.Status(); got.LastError != "the disk is full" || got.LatestScheduled.Sub(k.started) != 12*h {
			t.Errorf("after a failure the status is %+v", got)
		}
		if files, err := os.ReadDir(k.Directory); err != nil || len(files) != 2 {
			t.Errorf("a failed snapshot left %v, %v", files, err)
		}
		k.from.full.Store(false)
		k.at(t, 18*h+time.Minute, 12*h, 6*h)
		if k.Status().LastError == "" {
			t.Error("the error was forgotten before the next try")
		}
		k.at(t, 18*h+retryDelay, 18*h+retryDelay, 12*h)
		if got := k.Status(); got.LastError != "" || got.LatestScheduled.Sub(k.started) != 18*h+retryDelay {
			t.Errorf("after a success the status is %+v", got)
		}
	})
}

func TestRunFollowsAChangedSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := run(t, t.TempDir(), 24, 3)
		k.at(t, 2*h, 0)
		k.follows(3, 3)
		k.at(t, 3*h, 3*h, 0)
		k.at(t, 9*h, 9*h, 6*h, 3*h)
		k.follows(0, 3)
		k.at(t, 100*h, 9*h, 6*h, 3*h)
		k.follows(5, 1)
		k.at(t, 101*h, 100*h+10*time.Second)
	})
}

// A clock that was ahead leaves such a file behind.
func TestSnapshotFromTheFutureCountsOnceItsTimeHasCome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		ahead := "cadastre-n-" + time.Now().Add(9*h).UTC().Format(timeForm) + "-scheduled.snapshot"
		if err := os.WriteFile(filepath.Join(directory, ahead), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		k := run(t, directory, 6, 2)
		k.at(t, 0, 9*h, 0)
		k.at(t, 6*h, 9*h, 6*h, 0)
		k.at(t, 14*h, 9*h, 6*h, 0)
		k.at(t, 15*h, 15*h, 9*h)
	})
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}
