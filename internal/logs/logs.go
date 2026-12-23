// Package logs keeps the log readable.
package logs

import (
	"sync/atomic"
	"time"
)

const every = time.Minute

// Throttle limits how often one problem is logged, because each client can
// cause many. Each problem needs its own, or one would hide another.
type Throttle struct{ last atomic.Pointer[time.Time] }

func (t *Throttle) Allows(now time.Time) bool {
	last := t.last.Load()
	return (last == nil || now.Sub(*last) >= every) && t.last.CompareAndSwap(last, &now)
}
