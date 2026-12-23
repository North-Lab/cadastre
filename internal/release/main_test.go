package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestOnlyStaticBinariesWithAVersionPass(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/program\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	i := slices.IndexFunc(architectures, func(a architecture) bool { return a.name == runtime.GOARCH })
	if i < 0 {
		t.Skipf("we build nothing for %s", runtime.GOARCH)
	}
	own, other := architectures[i], architectures[(i+1)%len(architectures)]

	for name, test := range map[string]struct {
		mode, architecture, reason string
	}{
		"dynamic":           {"pie", runtime.GOARCH, "not static"},
		"another machine":   {"exe", other.name, "it is for"},
		"without a version": {"exe", runtime.GOARCH, "no version"},
	} {
		path := filepath.Join(dir, "program")
		command := exec.Command("go", "build", "-buildmode="+test.mode, "-buildvcs=false", "-o", path, ".")
		command.Dir = dir
		command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+test.architecture)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		if _, err := inspect(path, own.machine); err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %v, want %q", name, err, test.reason)
		}
	}
}
