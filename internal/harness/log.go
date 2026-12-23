package harness

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// LogBuffer keeps a log that is still being written while a test reads it.
type LogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *LogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *LogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Require waits until the log has the text.
func (l *LogBuffer) Require(t testing.TB, text string) {
	t.Helper()
	for start := time.Now(); !strings.Contains(l.String(), text); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > deadline {
			t.Fatalf("the log does not have %q: %s", text, l.String())
		}
	}
}

// Eventually waits until the check gives no error.
func Eventually(t testing.TB, check func() error) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		err := check()
		if err == nil {
			return
		}
		if time.Since(start) > deadline {
			t.Fatal(err)
		}
	}
}
