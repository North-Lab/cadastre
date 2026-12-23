// Package events carries what happens in a node to the parts that watch it, such
// as metrics and the query log, without ever making the node wait for them.
package events

import (
	"sync"
	"sync/atomic"
	"time"
)

// waitingLimit is how many events can wait for one consumer. It is enough for a
// busy node while a consumer pauses for a moment, and takes a few MB at most.
const waitingLimit = 8192

// Event is a wire.Answered, a forward.Asked or an audit.Entry. More kinds can
// follow, so a consumer ignores those that it does not know.
type Event any

// Stream is safe for concurrent use.
type Stream struct {
	closing   chan struct{}
	running   sync.WaitGroup
	mu        sync.RWMutex
	consumers []*consumer
}

type consumer struct {
	name    string
	wants   func(Event) bool
	waiting chan Event
	lost    atomic.Uint64
}

func NewStream() *Stream { return &Stream{closing: make(chan struct{})} }

// Consume calls handle for each event from now on that the consumer wants, one
// after the other, until the stream closes. Only handle may take its time:
// whoever publishes an event waits for wants.
func (s *Stream) Consume(name string, wants func(Event) bool, handle func(Event)) {
	c := &consumer{name: name, wants: wants, waiting: make(chan Event, waitingLimit)}
	s.mu.Lock()
	s.consumers = append(s.consumers, c)
	s.mu.Unlock()
	s.running.Go(func() {
		for {
			select {
			case e := <-c.waiting:
				handle(e)
			case <-s.closing:
				c.finish(handle)
				return
			}
		}
	})
}

func (c *consumer) finish(handle func(Event)) {
	for {
		select {
		case e := <-c.waiting:
			handle(e)
		default:
			return
		}
	}
}

// Publish never waits for a consumer. One that is too far behind loses the event.
func (s *Stream) Publish(e Event) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.consumers {
		if !c.wants(e) {
			continue
		}
		select {
		case c.waiting <- e:
		default:
			c.lost.Add(1)
		}
	}
}

// Lost returns how many events each consumer has lost.
func (s *Stream) Lost() map[string]uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lost := map[string]uint64{}
	for _, c := range s.consumers {
		lost[c.name] = c.lost.Load()
	}
	return lost
}

// Close gives the consumers a limited time to handle the events that wait.
func (s *Stream) Close(limit time.Duration) {
	close(s.closing)
	finished := make(chan struct{})
	go func() {
		s.running.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(limit):
	}
}
