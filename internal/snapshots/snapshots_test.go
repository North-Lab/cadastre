package snapshots

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/settings"
)

type source struct{ err error }

func (s *source) WriteSnapshot(to io.Writer) error {
	if _, err := io.WriteString(to, "{"); err != nil || s.err != nil {
		return errors.Join(err, s.err)
	}
	_, err := io.WriteString(to, "}\n")
	return err
}

// The main tests cannot wait for hours to pass.
func TestScheduleFollowsTheClock(t *testing.T) {
	t.Parallel()
	from := &source{}
	k := New(Options{Directory: filepath.Join(t.TempDir(), "new"), NodeID: "n", Version: "v", Source: from, Log: slog.New(slog.DiscardHandler)})
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	schedule := settings.SnapshotSchedule{IntervalHours: 6, Keep: 2}
	at := func(after time.Duration, want ...time.Duration) {
		t.Helper()
		k.now = func() time.Time { return start.Add(after) }
		k.follow(schedule)
		got, err := k.List()
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("after %s there are %+v, want %v", after, got, want)
		}
		for i, s := range got {
			if s.TakenAt.Sub(start) != want[i] {
				t.Errorf("after %s snapshot %d is from %s, want %s", after, i, s.TakenAt.Sub(start), want[i])
			}
			if _, _, err := Read(filepath.Join(k.Directory, s.Name)); err != nil {
				t.Errorf("%s: %v", s.Name, err)
			}
		}
	}
	const h = time.Hour
	at(0, 0)
	at(5*h, 0)
	at(6*h, 6*h, 0)
	at(12*h, 12*h, 6*h)

	from.err = errors.New("the disk is full")
	at(18*h, 12*h, 6*h)
	if k.Status().LastError != "the disk is full" {
		t.Errorf("the error is %q", k.Status().LastError)
	}
	if files, err := os.ReadDir(k.Directory); err != nil || len(files) != 2 {
		t.Errorf("a failed snapshot left %v, %v", files, err)
	}
	from.err = nil
	at(18*h+time.Minute, 12*h, 6*h)
	if k.Status().LastError == "" {
		t.Error("the error was forgotten before the next try")
	}
	at(18*h+retryDelay, 18*h+retryDelay, 12*h)
	if k.Status().LastError != "" {
		t.Errorf("after a success the error is %q", k.Status().LastError)
	}

	// The clock was ahead until now. What it left counts once its time has come.
	at(-24*h, 18*h+retryDelay, 12*h, -24*h)
	at(-23*h, 18*h+retryDelay, 12*h, -24*h)
	at(-18*h, 18*h+retryDelay, 12*h, -18*h, -24*h)
	at(-12*h, 18*h+retryDelay, 12*h, -12*h, -18*h)

	schedule.IntervalHours = 0
	at(100*h, 18*h+retryDelay, 12*h, -12*h, -18*h)
}
