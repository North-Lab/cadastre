// Package queue hands things on without making whoever has them wait.
package queue

import (
	"sync/atomic"
	"time"
)

// Queue is safe for concurrent use. While it is full, it loses what it is offered.
type Queue[T any] struct {
	waiting chan T
	lost    atomic.Uint64
	closing chan struct{}
	closed  chan struct{}
}

// New calls handle for each item, one after the other, until the queue closes.
func New[T any](limit int, handle func(T)) *Queue[T] {
	q := &Queue[T]{waiting: make(chan T, limit), closing: make(chan struct{}), closed: make(chan struct{})}
	go q.pass(handle)
	return q
}

// Offer never waits.
func (q *Queue[T]) Offer(item T) {
	select {
	case q.waiting <- item:
	default:
		q.lost.Add(1)
	}
}

// Lost returns how many items were lost.
func (q *Queue[T]) Lost() uint64 { return q.lost.Load() }

func (q *Queue[T]) pass(handle func(T)) {
	defer close(q.closed)
	for {
		select {
		case item := <-q.waiting:
			handle(item)
		case <-q.closing:
			for {
				select {
				case item := <-q.waiting:
					handle(item)
				default:
					return
				}
			}
		}
	}
}

// Close has the items handled that wait, but gives up after the limit.
func (q *Queue[T]) Close(limit time.Duration) {
	close(q.closing)
	select {
	case <-q.closed:
	case <-time.After(limit):
	}
}
