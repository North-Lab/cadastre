package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	module  = "module example\n\ngo 1.27\n"
	failing = `package a
import "testing"
func FuzzBreaks(f *testing.F) {
	f.Add("good")
	f.Fuzz(func(t *testing.T, text string) { if text != "good" { t.Error("it broke") } })
}
func TestThatIsNoFuzzer(t *testing.T) { t.Error("an ordinary test ran") }
`
	working = `package b_test
import "testing"
func FuzzWorks(f *testing.F) { f.Fuzz(func(*testing.T, []byte) {}) }
func FuzzWorksToo(f *testing.F) { f.Fuzz(func(*testing.T, int) {}) }
`
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEveryFuzzerRunsAndWhatOneFindsIsKeptAndShown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"go.mod": module, "a/a.go": "package a\n", "a/a_test.go": failing, "b/b.go": "package b\n", "b/b_test.go": working,
	})
	var out strings.Builder
	err := run(t.Context(), dir, options{each: time.Second}, &out)
	if err == nil || !strings.Contains(err.Error(), "FuzzBreaks") || strings.Contains(err.Error(), "FuzzWorks") {
		t.Errorf("the error is %v, want one about FuzzBreaks", err)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "a/testdata/fuzz/FuzzBreaks/*"))
	if len(kept) != 1 {
		t.Fatalf("the inputs %q are kept, want one\n%s", kept, &out)
	}
	for _, want := range []string{"FuzzBreaks", "FuzzWorks ", "FuzzWorksToo", kept[0], "go test fuzz v1", "string(", "it broke"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not have %q", want)
		}
	}
	if strings.Contains(out.String(), "an ordinary test ran") {
		t.Error("ordinary tests ran too")
	}
	if t.Failed() {
		t.Log(out.String())
	}
}

func TestNoFuzzerIsAnError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), dir, options{each: time.Second}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "no fuzzer") {
		t.Errorf("the error is %v", err)
	}
}
