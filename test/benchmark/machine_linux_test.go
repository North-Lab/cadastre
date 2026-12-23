package benchmark

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// machine describes what the benchmark runs on.
func machine(t *testing.T) string {
	t.Helper()
	info, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		t.Fatal(err)
	}
	model := "unknown CPU"
	for line := range strings.Lines(string(info)) {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
			model = strings.TrimSpace(value)
			break
		}
	}
	var system unix.Utsname
	if err := unix.Uname(&system); err != nil {
		t.Fatal(err)
	}
	var memory unix.Sysinfo_t
	if err := unix.Sysinfo(&memory); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d CPUs (%s), %d MiB of memory, Linux %s, %s",
		runtime.NumCPU(), model, uint64(memory.Totalram)*uint64(memory.Unit)>>20, unix.ByteSliceToString(system.Release[:]), runtime.Version())
}
