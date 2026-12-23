// Package blocklists downloads the blocklists on this node, and keeps the last
// good copy of each in memory and on disk. Nothing of it is replicated (ADR 0003).
package blocklists

import (
	"context"
	"errors"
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

// ErrStopped means that the node is stopping.
var ErrStopped = errors.New("the node is stopping")

// errForgotten means that a list was changed or deleted during its update.
var errForgotten = errors.New("the list is not the current one any more")

// errNoTurn means that whoever asked for an update stopped waiting for it.
var errNoTurn = errors.New("another update of the list is still running")

// Source says which blocklists there are.
type Source interface {
	// Subscriptions also returns a channel that closes when they may have changed.
	Subscriptions() ([]filtering.Blocklist, <-chan struct{})
}

// Status is what this node has of a list, and how its last check went.
type Status struct {
	// SHA256 is that of the file that the last good copy is from, and is empty while there is none.
	SHA256       string
	DomainCount  int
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
// starts with the last good copy of the old one.
type list struct {
	id, url string

	ctx  context.Context
	stop context.CancelFunc
	// turn holds a value while an update runs, so that one runs at a time.
	turn chan struct{}

	// Keeper.mu guards these.
	name      string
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

// Domains returns nothing until there is a last good copy of the list.
func (k *Keeper) Domains(id string) filtering.Domains { return (*k.domains.Load())[id] }

// Start loads the last good copies from disk, and then keeps them up to date in the background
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
		if known && current.url == b.URL {
			current.name = b.Name
			next[b.ID] = current
			continue
		}
		l := &list{id: b.ID, url: b.URL, name: b.Name, turn: make(chan struct{}, 1)}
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
		k.log.Warn("the last good copy of a blocklist cannot be read, so it is downloaded again", "blocklist", b.Name, "error", err)
		return nil
	}
	return c
}

// publish puts the last good copies into use. It needs both locks.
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
		if err := k.update(l.ctx, l); err != nil {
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

// update waits for its turn until ctx ends, but not longer than the list is
// followed. What went wrong with the list itself is also in its status.
func (k *Keeper) update(ctx context.Context, l *list) error {
	select {
	case l.turn <- struct{}{}:
		defer func() { <-l.turn }()
	case <-l.ctx.Done():
		return errForgotten
	case <-ctx.Done():
		return errors.Join(errNoTurn, ctx.Err())
	}
	err := k.fetch(l)
	if l.ctx.Err() != nil {
		return errForgotten
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	l.checkedAt, l.lastError = time.Now(), ""
	if err != nil {
		l.lastError = err.Error()
		k.log.Warn("a blocklist could not be updated", "blocklist", l.name, "error", err)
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
		status.SHA256, status.DomainCount, status.SkippedLines, status.DownloadedAt = c.SHA256, c.DomainCount, c.SkippedLines, c.DownloadedAt
	}
	return status
}

// Update checks one blocklist now. Its Status then says how that went. The context
// ends only the wait for a turn.
func (k *Keeper) Update(ctx context.Context, id string) error {
	for {
		l, err := k.current(ctx, id)
		if err != nil {
			return err
		}
		err = k.update(ctx, l)
		if errors.Is(err, errNoTurn) {
			return err
		}
		if !errors.Is(err, errForgotten) {
			return nil
		}
	}
}

// current looks at the subscriptions first, which can have changed just now.
func (k *Keeper) current(ctx context.Context, id string) (*list, error) {
	select {
	case <-k.started:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	synced := make(chan struct{})
	select {
	case k.syncs <- synced:
		<-synced
	case <-k.ctx.Done():
		return nil, ErrStopped
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	l, known := k.lists[id]
	if !known {
		return nil, problem.New(problem.NotFound, "", fmt.Sprintf("there is no blocklist with the ID %q", id))
	}
	return l, nil
}
