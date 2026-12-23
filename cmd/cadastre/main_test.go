package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersionPrintsToStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d, stderr %q", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "cadastre ") {
		t.Fatalf("stdout %q", stdout.String())
	}
}

func TestUnknownCommandFailsWithUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"nonsense"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}
