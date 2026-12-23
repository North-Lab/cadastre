package benchmark

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/harness"
)

// cpuTime is what the process has used of all CPUs since it started.
func cpuTime(t *testing.T, pid int) time.Duration {
	t.Helper()
	const ticksPerSecond = 100
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	// The name of the program comes before this, and can have spaces.
	_, rest, _ := strings.Cut(string(stat), ") ")
	fields := strings.Fields(rest)
	var ticks int
	for _, field := range fields[11:13] {
		n, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		ticks += n
	}
	return time.Duration(ticks) * time.Second / ticksPerSecond
}

func (n *node) metric(series string) float64 {
	n.t.Helper()
	value, found := harness.Metric(n.t, n.Scrape(), series)
	if !found {
		n.t.Fatalf("there is no %s", series)
	}
	return value
}
