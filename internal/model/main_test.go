package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// asTLC prints the configuration without its comments instead of checking it, and fails if
// that asks for it.
const asTLC = `#!/bin/sh
for file; do case $file in *.cfg) grep -v '^.\*' "$file"; grep -q FAIL "$file" && exit 12; exit 0;; esac; done
exit 1
`

func models(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fakeTLC(t *testing.T) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tlc")
	if err := os.WriteFile(path, []byte(asTLC), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", path}
}

func TestEachConfigurationMustGiveWhatItExpects(t *testing.T) {
	t.Parallel()
	const cleanOutput = "\nModel checking completed. No error has been found.\n"
	dir := models(t, map[string]string{
		"A.tla": "", "B.tla": "",
		"A-good.cfg":        `\* Expect: No error has been found.` + cleanOutput,
		"A-broken.cfg":      `\* Expect: Invariant Safe is violated.` + "\nError: Invariant Safe is violated.\nFAIL\n",
		"A-now-good.cfg":    `\* Expect: Invariant Safe is violated.` + cleanOutput,
		"B-other-error.cfg": `\* Expect: Invariant Safe is violated.` + "\nError: Invariant Other is violated.\nFAIL\n",
		"B-crashes.cfg":     `\* Expect: No error has been found.` + cleanOutput + "FAIL\n",
		"B-large-one.cfg":   `\* Expect: No error has been found.` + "\nnothing\n",
	})
	var out strings.Builder
	err := run(t.Context(), dir, fakeTLC(t), false, nil, &out)
	if err == nil {
		t.Fatal("there is no error")
	}
	for name, fails := range map[string]bool{
		"A-good": false, "A-broken": false, "A-now-good": true, "B-other-error": true, "B-crashes": true, "B-large-one": false,
	} {
		if strings.Contains(err.Error(), name+":") != fails {
			t.Errorf("%s fails: %t is wrong, in the error\n%v", name, !fails, err)
		}
	}
	if strings.Contains(out.String(), "B-large-one") {
		t.Error("a large configuration ran without being asked for")
	}

	if err := run(t.Context(), dir, fakeTLC(t), true, nil, &out); err == nil || !strings.Contains(err.Error(), "B-large-one:") {
		t.Errorf("the large configuration did not run: %v", err)
	}
	if err := run(t.Context(), dir, fakeTLC(t), false, []string{"A-good"}, &out); err != nil {
		t.Errorf("the only named configuration should pass: %v", err)
	}
	if err := run(t.Context(), dir, fakeTLC(t), false, []string{"A-missing"}, &out); err == nil {
		t.Error("a configuration that does not exist gives no error")
	}
}

func TestAConfigurationWithoutAnExpectationIsAnError(t *testing.T) {
	t.Parallel()
	dir := models(t, map[string]string{"A.tla": "", "A-silent.cfg": "No error has been found.\n"})
	if err := run(t.Context(), dir, fakeTLC(t), false, nil, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "Expect") {
		t.Errorf("the error is %v", err)
	}
	if err := run(t.Context(), t.TempDir(), fakeTLC(t), false, nil, &strings.Builder{}); err == nil {
		t.Error("a directory without configurations gives no error")
	}
}

func TestTheRepositorysConfigurationsAreComplete(t *testing.T) {
	t.Parallel()
	all, err := find("../../model")
	if err != nil {
		t.Fatal(err)
	}
	var small, broken int
	for _, c := range all {
		if !c.large {
			small++
		}
		if c.expect != passes {
			broken++
		}
	}
	if small == 0 || broken == 0 {
		t.Errorf("%d configurations are small and %d must fail, want some of both", small, broken)
	}
}

func TestOnlyTheKnownTLCIsUsed(t *testing.T) {
	t.Parallel()
	const known = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" // hello
	body := "hello"
	var asked int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Write([]byte(body))
	}))
	defer server.Close()
	dir := t.TempDir()
	var first os.FileInfo
	for range 2 {
		path, err := fetch(t.Context(), dir, server.URL, known)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if first != nil && !os.SameFile(first, info) {
			t.Error("a file that was there was written again")
		}
		first = info
		if text, _ := os.ReadFile(path); string(text) != body {
			t.Errorf("the file has %q", text)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("the directory has %v, want only the file", left)
	}
	if asked != 1 {
		t.Errorf("it was downloaded %d times, want once", asked)
	}

	body = "something else"
	other := t.TempDir()
	if _, err := fetch(t.Context(), other, server.URL, known); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("the error is %v, want one about the checksum", err)
	}
	if left, _ := os.ReadDir(other); len(left) != 0 {
		t.Errorf("%v was kept", left)
	}
	path, _ := fetch(t.Context(), dir, server.URL, known)
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch(t.Context(), dir, server.URL, known); err == nil {
		t.Error("a changed file was used without a check")
	}
}
