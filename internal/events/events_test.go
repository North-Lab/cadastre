package events_test

import (
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/events"
)

func everything(events.Event) bool { return true }

func TestStuckConsumerLosesEventsAndDelaysNobody(t *testing.T) {
	t.Parallel()
	const published = 20000
	stream := events.NewStream()
	release := make(chan struct{})
	stream.Consume("stuck", everything, func(events.Event) { <-release })
	evens := make(chan int, published)
	stream.Consume("evens", func(e events.Event) bool { return e.(int)%2 == 0 }, func(e events.Event) { evens <- e.(int) })

	var got []int
	for i := range published {
		stream.Publish(i)
		if i%2 == 0 {
			got = append(got, <-evens)
		}
	}
	lost := stream.Lost()
	if lost["stuck"] == 0 || lost["stuck"] >= published || lost["evens"] != 0 {
		t.Errorf("lost %v", lost)
	}
	if len(got) != published/2 || !slices.IsSorted(got) {
		t.Errorf("the other consumer got %d events, want %d in order", len(got), published/2)
	}

	stream.Close(time.Millisecond)
	close(release)
}

func TestCloseHandlesWhatWaits(t *testing.T) {
	t.Parallel()
	stream := events.NewStream()
	started, release := make(chan struct{}, 3), make(chan struct{})
	var handled []int
	stream.Consume("slow", everything, func(e events.Event) {
		started <- struct{}{}
		<-release
		handled = append(handled, e.(int))
	})
	for i := range 3 {
		stream.Publish(i)
	}
	<-started
	close(release)
	stream.Close(time.Minute)
	if !slices.Equal(handled, []int{0, 1, 2}) {
		t.Errorf("handled %v", handled)
	}
}
