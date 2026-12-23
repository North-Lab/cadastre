package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/harness"
)

func TestOnlyWhatTheGuardHoldsBackIsNoErrorInTheLog(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		err   error
		level slog.Level
	}{
		"held back":            {errHeldBack, slog.LevelDebug},
		"held back, with more": {fmt.Errorf("sending: %w", errHeldBack), slog.LevelDebug},
		"another error":        {errors.New("no answer"), slog.LevelError},
	} {
		var written bytes.Buffer
		log := slog.New(slog.NewTextHandler(&written, &slog.HandlerOptions{Level: slog.LevelDebug}))
		raftLogger(log).Error("failed to appendEntries to", "peer", "node-2", "error", test.err)
		if got := written.String(); !strings.Contains(got, "level="+test.level.String()+" ") {
			t.Errorf("%s: the log has %q, want level %s", name, got, test.level)
		}
	}
}

// This also needs Raft to give its logger the error itself, and not only its text.
func TestRemovalLogsNoErrorForWhatTheGuardHoldsBack(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var logged harness.LogBuffer
	secrets := newSecrets(t, 1)
	leader, err := Open(Options{
		DataDir: t.TempDir(), ID: "node-1", Secrets: secrets, Events: events.NewStream(), Listener: listener,
		Log: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { leader.Close() })
	if err := leader.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	openJoined(t, leader, "node-2", secrets)
	if err := leader.RemoveNode(t.Context(), origin, "node-2"); err != nil {
		t.Fatal(err)
	}
	logged.Require(t, errHeldBack.Error())
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, errHeldBack.Error()) && !strings.Contains(line, "level=DEBUG ") {
			t.Errorf("an operator sees %s", line)
		}
	}
}
