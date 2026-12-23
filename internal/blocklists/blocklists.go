// Package blocklists downloads the blocklists on this node, and keeps the last
// good copy of each in memory and on disk. Nothing of it is replicated (ADR 0003).
package blocklists

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/problem"
)

const (
	checkInterval   = 6 * time.Hour
	firstRetryDelay = time.Minute
	maxRetryDelay   = time.Hour
)

// Source says which blocklists there are.
type Source interface {
	// Subscriptions also returns a channel that closes when they may have changed.
	Subscriptions() ([]filtering.Blocklist, <-chan struct{})
}

// Status is what this node has of a list, and how its last check went.
type Status struct {
	// SHA256 is that of the file in use, and is empty while there is none.
	SHA256       string
	Domains      int
	SkippedLines int
	DownloadedAt time.Time
	// CheckedAt is zero until the first check since the node started.
	CheckedAt time.Time
	// LastError is why the last check failed, and is empty if it did not.
	LastError string
}

// Keeper is safe for concurrent use.
type Keeper struct {
	dir    string
	client *http.Client
	log    *slog.Logger
	// ctx ends when the node stops. It is set before started closes.
	ctx     context.Context
	source  Source
	started chan struct{}
	stopped chan struct{}
	// syncs asks for a look at the subscriptions, and has a channel to close after it.
	syncs chan chan struct{}

	// domains has those of each list by its ID. Queries read it without a lock.
	domains atomic.Pointer[map[string]filtering.Domains]

	// installing lets one version at a time be read and put into use, which limits
	// the memory and CPU that updates take.
	installing sync.Mutex

	mu    sync.Mutex
	lists map[string]*list
	// running counts the lists that are kept up to date. Only sync adds to it.
	running sync.WaitGroup
}

// list is one subscription with one URL. Another URL makes it another list, which
// starts with the copy of the old one.
type list struct {
	filtering.Blocklist
	ctx  context.Context
	stop context.CancelFunc
	// updating lets one update at a time run.
	updating sync.Mutex

	// Keeper.mu guards these.
	copy      *listCopy
	checkedAt time.Time
	lastError string
}

// New returns a Keeper that has no lists until it is started.
func New(dir string, transport http.RoundTripper, log *slog.Logger) *Keeper {
	k := &Keeper{
		dir: dir, client: newClient(transport), log: log,
		started: make(chan struct{}), stopped: make(chan struct{}), syncs: make(chan chan struct{}),
		lists: map[string]*list{},
	}
	k.domains.Store(&map[string]filtering.Domains{})
	return k
}

// Domains returns nothing until there is a copy of the list.
func (k *Keeper) Domains(id string) filtering.Domains { return (*k.domains.Load())[id] }

// Start loads the copies on disk, and then keeps them up to date in the background
// until the context ends.
func (k *Keeper) Start(ctx context.Context, source Source) error {
	if err := os.MkdirAll(k.dir, 0o700); err != nil {
		return err
	}
	// A crash can leave these.
	if err := k.removeFiles(temporarySuffix, func(string) bool { return true }); err != nil {
		return err
	}
	k.ctx, k.source = ctx, source
	changed := k.sync()
	close(k.started)
	go k.follow(changed)
	return nil
}

// Wait returns when the background work has ended.
func (k *Keeper) Wait() {
	select {
	case <-k.started:
		<-k.stopped
	default:
	}
}

func (k *Keeper) follow(changed <-chan struct{}) {
	defer close(k.stopped)
	for {
		select {
		case <-changed:
			changed = k.sync()
		case done := <-k.syncs:
			changed = k.sync()
			close(done)
		case <-k.ctx.Done():
			k.running.Wait()
			return
		}
	}
}

// sync starts following new lists and forgets those that are gone.
func (k *Keeper) sync() (changed <-chan struct{}) {
	k.installing.Lock()
	defer k.installing.Unlock()
	subscribed, changed := k.source.Subscriptions()
	k.mu.Lock()
	defer k.mu.Unlock()
	next := make(map[string]*list, len(subscribed))
	for _, b := range subscribed {
		current, known := k.lists[b.ID]
		if known && current.URL == b.URL {
			next[b.ID] = current
			continue
		}
		l := &list{Blocklist: b}
		if known {
			l.copy = current.copy
		} else {
			l.copy = k.loadOrWarn(b)
		}
		l.ctx, l.stop = context.WithCancel(k.ctx)
		next[b.ID] = l
		k.running.Go(func() { k.keepUpToDate(l) })
	}
	for id, l := range k.lists {
		if next[id] != l {
			l.stop()
		}
	}
	k.lists = next
	k.publish()
	if err := k.removeOthers(func(id string) bool { return next[id] != nil }); err != nil {
		k.log.Warn("old blocklists could not be deleted", "error", err)
	}
	return changed
}

func (k *Keeper) loadOrWarn(b filtering.Blocklist) *listCopy {
	c, err := k.load(b.ID)
	if err != nil {
		k.log.Warn("the stored copy of a blocklist cannot be used, so it is downloaded again", "blocklist", b.Name, "error", err)
		return nil
	}
	return c
}

// publish puts the copies into use. It needs both locks.
func (k *Keeper) publish() {
	domains := make(map[string]filtering.Domains, len(k.lists))
	for id, l := range k.lists {
		if l.copy != nil {
			domains[id] = l.copy.domains
		}
	}
	k.domains.Store(&domains)
}

func (k *Keeper) keepUpToDate(l *list) {
	retry := firstRetryDelay
	for {
		delay := checkInterval
		if err := k.update(l); err != nil {
			delay, retry = retry, min(2*retry, maxRetryDelay)
		} else {
			retry = firstRetryDelay
		}
		select {
		case <-time.After(delay):
		case <-l.ctx.Done():
			return
		}
	}
}

func (k *Keeper) update(l *list) error {
	l.updating.Lock()
	defer l.updating.Unlock()
	err := k.fetch(l)
	if l.ctx.Err() != nil {
		return l.ctx.Err()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	l.checkedAt, l.lastError = time.Now(), ""
	if err != nil {
		l.lastError = err.Error()
		k.log.Warn("a blocklist could not be updated", "blocklist", l.Name, "error", err)
	}
	return err
}

// Status returns what the node has of a blocklist, which is nothing until it has
// seen the subscription.
func (k *Keeper) Status(b filtering.Blocklist) Status {
	k.mu.Lock()
	defer k.mu.Unlock()
	l, known := k.lists[b.ID]
	if !known {
		return Status{}
	}
	status := Status{CheckedAt: l.checkedAt, LastError: l.lastError}
	if c := l.copy; c != nil {
		status.SHA256, status.Domains, status.SkippedLines, status.DownloadedAt = c.SHA256, c.Domains, c.SkippedLines, c.DownloadedAt
	}
	return status
}

// Update checks one blocklist now. Its Status then says how that went. The context ends
// only the wait for a turn.
func (k *Keeper) Update(ctx context.Context, id string) error {
	select {
	case <-k.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	synced := make(chan struct{})
	select {
	case k.syncs <- synced:
		<-synced
	case <-k.ctx.Done():
		return k.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
	k.mu.Lock()
	l, known := k.lists[id]
	k.mu.Unlock()
	if !known {
		return problem.New(problem.NotFound, "", fmt.Sprintf("there is no blocklist with the ID %q", id))
	}
	k.update(l)
	return nil
}
