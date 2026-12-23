package cluster

import (
	"sync"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/events"
)

// unpublished holds the audit entries of applied changes back from the event stream
// until the node has recorded on disk that those changes are committed. After a
// restart, that record so tells which changes were published before (ADR 0021).
type unpublished struct {
	stream *events.Stream
	// before is the last change that counts as published since before the start.
	before  uint64
	mu      sync.Mutex
	waiting []unpublishedEntry
}

type unpublishedEntry struct {
	index uint64
	entry audit.Entry
}

func (u *unpublished) add(index uint64, entry audit.Entry) {
	if index <= u.before {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.waiting = append(u.waiting, unpublishedEntry{index, entry})
}

// publish hands on the entries of the changes up to the recorded one, in their order.
func (u *unpublished) publish(recorded uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for len(u.waiting) > 0 && u.waiting[0].index <= recorded {
		u.stream.Publish(u.waiting[0].entry)
		u.waiting = u.waiting[1:]
	}
}
