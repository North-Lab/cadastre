package logs

import (
	"testing"
	"time"
)

func TestProblemIsLoggedAgainAfterAWhile(t *testing.T) {
	t.Parallel()
	var problem Throttle
	start := time.Now()
	for _, test := range []struct {
		after time.Duration
		want  bool
	}{
		{0, true},
		{every - time.Nanosecond, false},
		{every, true},
		{2*every - time.Nanosecond, false},
		{2 * every, true},
	} {
		if got := problem.Allows(start.Add(test.after)); got != test.want {
			t.Errorf("after %s it is logged: %v, want %v", test.after, got, test.want)
		}
	}
}
