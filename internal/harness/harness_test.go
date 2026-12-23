package harness

import (
	"fmt"
	"strings"
	"testing"
)

func TestMain(m *testing.M) { Main(m) }

// outcome is a test whose failure and log the real test can inspect.
type outcome struct {
	testing.TB
	failed   bool
	logged   strings.Builder
	cleanups []func()
}

func (o *outcome) Failed() bool                 { return o.failed }
func (o *outcome) Logf(format string, a ...any) { fmt.Fprintf(&o.logged, format, a...) }
func (o *outcome) Cleanup(f func())             { o.cleanups = append(o.cleanups, f) }
func (o *outcome) finish() {
	for _, f := range o.cleanups {
		f()
	}
}

func TestNodeLogIsShownOnlyWhenTheTestFails(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		o := &outcome{TB: t, failed: failed}
		Start(o, NewConfig(t))
		o.finish()
		if shown := strings.Contains(o.logged.String(), "node ready"); shown != failed {
			t.Errorf("test failed: %v, log shown: %v\n%s", failed, shown, o.logged.String())
		}
	}
}
