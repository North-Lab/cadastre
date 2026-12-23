package queue

import (
	"slices"
	"testing"
	"time"
)

func TestFullQueueLosesWhatItIsOfferedAndHandlesTheRestInOrder(t *testing.T) {
	t.Parallel()
	const limit, offered = 10, 30
	resume := make(chan struct{})
	var handled []int
	q := New(limit, func(i int) {
		<-resume
		handled = append(handled, i)
	})
	for i := range offered {
		q.Offer(i)
	}
	lost := int(q.Lost())
	if lost != offered-limit && lost != offered-limit-1 {
		t.Errorf("%d of %d items were lost", lost, offered)
	}
	close(resume)
	q.Close(time.Minute)
	if len(handled) != offered-lost || !slices.IsSorted(handled) || handled[0] != 0 {
		t.Errorf("handled %v, and %d were lost", handled, lost)
	}
}

func TestClosingAStuckQueueEnds(t *testing.T) {
	t.Parallel()
	stuck := make(chan struct{})
	defer close(stuck)
	q := New(1, func(int) { <-stuck })
	q.Offer(1)
	q.Close(time.Millisecond)
}
