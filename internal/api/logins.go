package api

import (
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
)

const loginInterval = time.Hour

// loginRecorder puts the emergency admin's logins in the audit history. Every
// request with the password is a login, so it records one an hour for each
// address, or reading the history would fill it.
type loginRecorder struct {
	record func(audit.Origin) error
	log    *slog.Logger

	mu       sync.Mutex
	recorded map[netip.Addr]time.Time
}

// loggedIn never refuses a login, because the emergency admin must get in while
// the cluster cannot commit anything.
func (r *loginRecorder) loggedIn(client netip.Addr, origin audit.Origin) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for other, at := range r.recorded {
		if time.Since(at) >= loginInterval {
			delete(r.recorded, other)
		}
	}
	if _, ok := r.recorded[client]; ok {
		return
	}
	if err := r.record(origin); err != nil {
		r.log.Warn("the emergency admin logged in without an entry in the audit history", "client", client, "error", err)
		return
	}
	r.recorded[client] = time.Now()
}
