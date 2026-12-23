// Package events carries what happens in a node to the parts that watch it, such
// as metrics and the query log, without ever making the node wait for them.
package events

import (
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/queue"
)

// waitingLimit is how many events can wait for one consumer. It is enough for a
// busy node while a consumer pauses for a moment, and takes a few MB at most.
const waitingLimit = 8192

// Event is a wire.Answered, a forward.Asked or an audit.Entry. More kinds can
// follow, so a consumer ignores those that it does not know.
type Event any

// Stream is safe for concurrent use.
type Stream struct {
	mu        sync.RWMutex
	consumers []consumer
}

type consumer struct {
	name   string
	wants  func(Event) bool
	events *queue.Queue[Event]
}

func NewStream() *Stream { return &Stream{} }

// Consume calls handle for each event from now on that the consumer wants, one
// after the other, until the stream closes. Only handle may take its time:
// whoever publishes an event waits for wants.
func (s *Stream) Consume(name string, wants func(Event) bool, handle func(Event)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumers = append(s.consumers, consumer{name, wants, queue.New(waitingLimit, handle)})
}

// Publish never waits for a consumer. One that is too far behind loses the event.
func (s *Stream) Publish(e Event) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.consumers {
		if c.wants(e) {
			c.events.Offer(e)
		}
	}
}

// Lost returns how many events each consumer has lost.
func (s *Stream) Lost() map[string]uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lost := map[string]uint64{}
	for _, c := range s.consumers {
		lost[c.name] = c.events.Lost()
	}
	return lost
}

// Close gives the consumers a limited time to handle the events that wait.
func (s *Stream) Close(limit time.Duration) {
	s.mu.RLock()
	consumers := slices.Clone(s.consumers)
	s.mu.RUnlock()
	var closing sync.WaitGroup
	for _, c := range consumers {
		closing.Go(func() { c.events.Close(limit) })
	}
	closing.Wait()
}
