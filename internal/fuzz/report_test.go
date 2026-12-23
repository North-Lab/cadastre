package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func checkReport(t *testing.T, path string, wanted ...string) {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range wanted {
		if !strings.Contains(string(text), want) {
			t.Errorf("the report does not have %q:\n%s", want, text)
		}
	}
}

func TestAffectedFuzzersRunTogetherAndTheReportHasWhatTheyDid(t *testing.T) {
	t.Parallel()
	dir, base := newRepository(t)
	const slow = `package slow
import ("testing"; "time")
func FuzzSlow(f *testing.F) { f.Fuzz(func(*testing.T, []byte) { time.Sleep(200*time.Millisecond) }) }
`
	write(t, dir, map[string]string{
		"a/a.go": "package a\n", "a/a_test.go": failing, "shared/new.go": "package shared\n", "slow/slow.go": "package slow\n", "slow/slow_test.go": slow,
	})
	path := filepath.Join(t.TempDir(), "report.md")
	var out strings.Builder
	err := run(t.Context(), dir, options{each: 3 * time.Second, since: "main", together: true, report: path}, &out)
	if err == nil || !strings.Contains(err.Error(), "FuzzBreaks") || !strings.Contains(err.Error(), "FuzzSlow in example/slow proves nothing") || strings.Contains(err.Error(), "FuzzIt") {
		t.Errorf("the error is %v, want one about FuzzBreaks and FuzzSlow", err)
	}
	for _, want := range []string{"FuzzBreaks | --- FAIL", "FuzzIt | ", "FuzzSlow | "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not have %q:\n%s", want, &out)
		}
	}
	checkReport(t, path, base, gitIn(t, dir, "rev-parse", "HEAD")+", with changes that are not committed", "3 of 4 fuzzers for 3s each, all at once", " processors, ",
		"| `FuzzIt` | `m/user` | 3s |", "| no failure |", "**proves nothing:**", "**failed**", "it broke", "`m/a/testdata/fuzz/FuzzBreaks/", "go test fuzz v1", "`FuzzAlone`: nothing changed")
	if text, _ := os.ReadFile(path); strings.Contains(string(text), filepath.Dir(dir)) {
		t.Errorf("the report has paths of this machine:\n%s", text)
	}
}

func TestInterruptedRunEndsAtOnceAndSaysSo(t *testing.T) {
	t.Parallel()
	dir, _ := newRepository(t)
	path := filepath.Join(t.TempDir(), "report.md")
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	reader, writer := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, dir, options{each: time.Hour, together: true, report: path}, writer)
		writer.Close()
	}()
	var since time.Time
	for lines := bufio.NewScanner(reader); lines.Scan(); {
		if since.IsZero() && strings.Contains(lines.Text(), "| fuzz: elapsed") {
			interrupt()
			since = time.Now()
		}
	}
	if err := <-ended; !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "Fuzz") {
		t.Errorf("the error is %v", err)
	}
	// Go's command would only be killed after a minute.
	if took := time.Since(since); took > 40*time.Second {
		t.Errorf("the run ended %s after the interrupt", took)
	}
	checkReport(t, path, "The run was interrupted", "| interrupted |")
}

func TestProcessorsAreShared(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ processors, fuzzers, most, sum int }{{10, 4, 3, 10}, {2, 5, 1, 5}, {8, 1, 8, 8}} {
		most, sum := 0, 0
		for i := range test.fuzzers {
			workers := share(test.processors, test.fuzzers, i)
			most, sum = max(most, workers), sum+workers
		}
		if most != test.most || sum != test.sum {
			t.Errorf("%d fuzzers share %d processors as %d workers, at most %d for one", test.fuzzers, test.processors, sum, most)
		}
	}
}

func TestLinesOfOneFuzzerStayWholeAndItsProgressIsRare(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	lines := &prefixed{prefix: "FuzzX | ", to: &out, console: new(sync.Mutex)}
	for _, part := range []string{"fuzz: elapsed: 0s, gathering", " baseline coverage: 0/1 completed\nfuzz: elapsed: 3s, execs: 5 (1/sec), new interesting: 0 (total: 1)\nPA", "SS\nthe end"} {
		lines.Write([]byte(part))
	}
	lines.flush()
	if want := "FuzzX | fuzz: elapsed: 0s, gathering baseline coverage: 0/1 completed\nFuzzX | PASS\nFuzzX | the end\n"; out.String() != want {
		t.Errorf("the output is\n%s\nwant\n%s", &out, want)
	}
}

func TestResultIsWhatGoSaidLast(t *testing.T) {
	t.Parallel()
	const output = "fuzz: elapsed: 57s, execs: 900 (9/sec), new interesting: 3 (total: 7)\nfuzz: elapsed: 1m0s, execs: 6000 (1/sec), new interesting: 5 (total: 9)\nPASS\n"
	got := newResult(fuzzer{name: "FuzzX"}, output, nil)
	if got.elapsed != time.Minute || got.inputs != 6000 || got.newCode != 5 || got.triedTooFew() {
		t.Errorf("the result is %+v", got)
	}
	if got := newResult(fuzzer{}, "fuzz: elapsed: 1m0s, execs: 5999 (1/sec), new interesting: 5 (total: 9)\n", nil); !got.triedTooFew() {
		t.Error("fewer inputs than the limit are enough")
	}
	if got := newResult(fuzzer{}, "fuzz: elapsed: 1m0s, gathering baseline coverage: 3/9 completed\n", nil); !got.triedTooFew() {
		t.Error("a fuzzer that never came to new inputs proves something")
	}
	// It found something, which proves enough.
	if got := newResult(fuzzer{}, "fuzz: elapsed: 1s, minimizing\n--- FAIL: FuzzX\n", errors.New("exit status 1")); got.triedTooFew() || got.failure() != "--- FAIL: FuzzX\n" {
		t.Errorf("the failure is %q", got.failure())
	}
}

func TestLongFailureWithFencesFitsInAComment(t *testing.T) {
	t.Parallel()
	const many = 15
	broken := result{
		fuzzer: fuzzer{name: "FuzzX", dir: "."}, err: errors.New("x"), output: "--- FAIL\n" + strings.Repeat("ä```", 1<<20),
		failing: []failingInput{{".", strings.Repeat("````x", 1<<20)}},
	}
	r := report{results: make([]result, many)}
	for i := range r.results {
		r.results[i] = broken
	}
	text := r.markdown()
	if len(text) > 65536 || !strings.Contains(text, "`````\n````x") || !strings.Contains(text, "bytes more") {
		t.Errorf("the report has %d bytes:\n%.3000s", len(text), text)
	}
}
