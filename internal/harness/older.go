package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/North-Lab/cadastre/internal/formats"
)

// UseOlderVersion runs the node with a version of Cadastre that does not know the
// operation "create-audit-retention" yet, as in the middle of an upgrade. Its
// replicated state stops at such a change (ADR 0002).
func (c *Config) UseOlderVersion(t testing.TB) {
	t.Helper()
	c.binary = c.Path("cadastre-older")
	buildChanged(t, c.Dir, c.binary, "internal/settings/change.go", map[string]string{`"create-audit-retention"`: `"not-known-yet"`})
}

// laterVersions are built once for all tests of a package, by how many formats more they
// read than this version.
var laterVersions [2]struct {
	once   sync.Once
	binary string
}

// UseNextVersion runs the node with a version of Cadastre that also reads the format after
// the newest one of this version. A new format starts after seconds there.
func (c *Config) UseNextVersion(t testing.TB) {
	t.Helper()
	c.useLaterVersion(t, 1)
}

// UseVersionAfterNext runs it with one that reads another format more, and so cannot take
// part in a cluster that uses the newest one of this version.
func (c *Config) UseVersionAfterNext(t testing.TB) {
	t.Helper()
	c.useLaterVersion(t, 2)
}

func (c *Config) useLaterVersion(t testing.TB, more int) {
	t.Helper()
	later := &laterVersions[more-1]
	later.once.Do(func() {
		dir := filepath.Dir(binaryPath)
		binary := filepath.Join(dir, fmt.Sprintf("cadastre-later-%d", more))
		buildChanged(t, dir, binary, "internal/formats/formats.go", map[string]string{
			fmt.Sprintf("Newest = %d\n", formats.Newest): fmt.Sprintf("Newest = %d\n", formats.Newest+more),
			"Settle = 10 * time.Minute":                  "Settle = 2 * time.Second",
			"Poll = 5 * time.Second":                     "Poll = 200 * time.Millisecond",
		}, "-ldflags", "-X github.com/North-Lab/cadastre/internal/version.stamped=v-next")
		later.binary = binary
	})
	if later.binary == "" {
		t.Fatal("the later version could not be built")
	}
	c.binary = later.binary
}

// UseVersionThatCompacts runs it with one whose Raft takes a snapshot at once, and removes
// from the log what that has. This version does that only after thousands of changes.
func (c *Config) UseVersionThatCompacts(t testing.TB) {
	t.Helper()
	c.binary = c.Path("cadastre-compacts")
	const id = "config.LocalID = n.id\n"
	buildChanged(t, c.Dir, c.binary, "internal/cluster/cluster.go", map[string]string{
		id: id + "\tconfig.SnapshotThreshold, config.SnapshotInterval, config.TrailingLogs = 1, 100*time.Millisecond, 0\n",
	})
}

// UseThisVersion goes back to the version that Main built.
func (c *Config) UseThisVersion() { c.binary = "" }

// buildChanged builds the binary after it has replaced each of the texts in one file of the
// source, which itself stays as it is.
func buildChanged(t testing.TB, dir, binary, file string, texts map[string]string, flags ...string) {
	t.Helper()
	found, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/North-Lab/cadastre").Output()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(strings.TrimSpace(string(found)), file)
	code, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	changed := string(code)
	for old, replacement := range texts {
		if !strings.Contains(changed, old) {
			t.Fatalf("%s does not have %q", source, old)
		}
		changed = strings.Replace(changed, old, replacement, 1)
	}
	replaced := binary + ".go.txt"
	if err := os.WriteFile(replaced, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {source: replaced}})
	if err != nil {
		t.Fatal(err)
	}
	listed := filepath.Join(dir, filepath.Base(binary)+"-overlay.json")
	if err := os.WriteFile(listed, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := build(binary, append([]string{"-overlay", listed}, flags...)...); err != nil {
		t.Fatal(err)
	}
}
