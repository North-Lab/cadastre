package harness

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// PeakMemory is the most bytes that the node's process ever had in RAM.
func (n *Node) PeakMemory() int {
	n.t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", n.PID()))
	if err != nil {
		n.t.Fatal(err)
	}
	for line := range strings.Lines(string(status)) {
		if fields := strings.Fields(line); fields[0] == "VmHWM:" {
			kilobytes, err := strconv.Atoi(fields[1])
			if err != nil {
				n.t.Fatal(err)
			}
			return kilobytes << 10
		}
	}
	n.t.Fatal("there is no VmHWM")
	return 0
}
