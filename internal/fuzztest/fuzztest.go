// Package fuzztest has what the fuzzers share.
package fuzztest

import (
	"context"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// Errors collects what the code under test logs as an error. A node recovers from
// a panic and logs it, so without this a fuzzer would not notice one. Go's HTTP server
// does so too, at whatever level it was given.
type Errors struct {
	// Logged gets a value when there is an error.
	Logged chan struct{}

	mu     sync.Mutex
	logged []string
}

func NewErrors() *Errors { return &Errors{Logged: make(chan struct{}, 1)} }

func (e *Errors) Log() *slog.Logger { return slog.New(errorHandler{errors: e}) }

// Check fails the test if there was an error since the last call.
func (e *Errors) Check(t testing.TB) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, text := range e.logged {
		t.Errorf("the node logged an error: %s", text)
	}
	e.logged = nil
	select {
	case <-e.Logged:
	default:
	}
}

type errorHandler struct {
	errors *Errors
	with   []slog.Attr
}

func (h errorHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h errorHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < slog.LevelError && !strings.HasPrefix(r.Message, "http: panic serving") {
		return nil
	}
	var text strings.Builder
	text.WriteString(r.Message)
	write := func(a slog.Attr) bool { text.WriteString(" " + a.String()); return true }
	for _, a := range h.with {
		write(a)
	}
	r.Attrs(write)
	h.errors.mu.Lock()
	defer h.errors.mu.Unlock()
	h.errors.logged = append(h.errors.logged, text.String())
	select {
	case h.errors.Logged <- struct{}{}:
	default:
	}
	return nil
}

func (h errorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.with = append(h.with[:len(h.with):len(h.with)], attrs...)
	return h
}

func (h errorHandler) WithGroup(string) slog.Handler { return h }

// hangTime is far longer than any input takes, also on a busy machine, and much shorter
// than a run of a fuzzer, which ends without a failure even if an input still hangs.
const hangTime = 10 * time.Second

// EndIfHung ends the process if the test does not end. Go's fuzzing has no limit of its
// own for one input, but keeps the input that a process ended with.
func EndIfHung(t testing.TB) { endAfter(t, hangTime) }

func endAfter(t testing.TB, limit time.Duration) {
	timer := time.AfterFunc(limit, func() {
		debug.SetTraceback("all")
		panic("an input hangs")
	})
	t.Cleanup(func() { timer.Stop() })
}
