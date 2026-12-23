package api

import (
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
)

const (
	loginInterval      = time.Hour
	loginRetryInterval = time.Minute
	loginRecordTimeout = 2 * time.Second
)

// loginRecorder puts the emergency admin's logins in the audit history. Every
// request with the password is a login, so it records one an hour for each
// address, or reading the history would fill it.
type loginRecorder struct {
	record func(audit.Origin) error
	log    *slog.Logger

	mu sync.Mutex
	// next is when the next login from an address is recorded.
	next map[netip.Addr]time.Time
}

func newLoginRecorder(record func(audit.Origin) error, log *slog.Logger) *loginRecorder {
	return &loginRecorder{record: record, log: log, next: map[netip.Addr]time.Time{}}
}

// loggedIn never refuses a login or delays it for long, because the emergency
// admin must get in while the cluster cannot commit anything.
func (r *loginRecorder) loggedIn(client netip.Addr, origin audit.Origin) {
	if !r.isDue(client) {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.record(origin); err != nil {
			r.log.Warn("the emergency admin logged in without an entry in the audit history", "client", client, "error", err)
			r.waitFor(client, loginRetryInterval)
		}
	}()
	select {
	case <-done:
	case <-time.After(loginRecordTimeout):
	}
}

// isDue also makes the logins that follow wait for their turn, so that only one
// of several at the same time is recorded.
func (r *loginRecorder) isDue(client netip.Addr) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for other, next := range r.next {
		if !now.Before(next) {
			delete(r.next, other)
		}
	}
	if _, waits := r.next[client]; waits {
		return false
	}
	r.next[client] = now.Add(loginInterval)
	return true
}

func (r *loginRecorder) waitFor(client netip.Addr, interval time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next[client] = time.Now().Add(interval)
}
