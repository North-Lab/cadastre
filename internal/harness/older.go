package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// UseOlderVersion runs the node with a version of Cadastre that does not know the
// operation "create-audit-retention" yet, as in the middle of an upgrade. Its
// replicated state stops at such a change (ADR 0002).
func (c *Config) UseOlderVersion(t testing.TB) {
	t.Helper()
	found, err := exec.Command("go", "list", "-f", "{{.Dir}}", "github.com/North-Lab/cadastre/internal/settings").Output()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(strings.TrimSpace(string(found)), "change.go")
	code, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	older := bytes.Replace(code, []byte(`"create-audit-retention"`), []byte(`"not-known-yet"`), 1)
	if bytes.Equal(older, code) {
		t.Fatalf("%s does not have the operation", source)
	}
	c.WriteFile(t, "change.go", string(older))
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {source: c.Path("change.go")}})
	if err != nil {
		t.Fatal(err)
	}
	c.WriteFile(t, "overlay.json", string(overlay))
	c.binary = c.Path("cadastre-older")
	if err := build(c.binary, "-overlay", c.Path("overlay.json")); err != nil {
		t.Fatal(err)
	}
}
