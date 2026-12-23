package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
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
func FuzzSlow(f *testing.F) { f.Fuzz(func(*testing.T, []byte) { time.Sleep(time.Second) }) }
`
	write(t, dir, map[string]string{
		"a/a.go": "package a\n", "a/a_test.go": failing, "shared/new.go": "package shared\n", "slow/slow.go": "package slow\n", "slow/slow_test.go": slow,
	})
	path := filepath.Join(t.TempDir(), "report.md")
	var out strings.Builder
	err := run(t.Context(), dir, options{each: 3 * time.Second, since: "main", together: true, report: path}, &out)
	if err == nil || !strings.Contains(err.Error(), "FuzzBreaks") || strings.Contains(err.Error(), "FuzzSlow") || strings.Contains(err.Error(), "FuzzIt") {
		t.Errorf("the error is %v, want one about only FuzzBreaks", err)
	}
	for _, want := range []string{"FuzzBreaks | --- FAIL", "FuzzIt | ", "FuzzSlow | ", "FuzzSlow in example/slow is slow"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not have %q:\n%s", want, &out)
		}
	}
	checkReport(t, path, base, gitIn(t, dir, "rev-parse", "HEAD")+", with changes that are not committed", "3 of 4 fuzzers for 3s each, all at once", " processors, ",
		"| `FuzzIt` | `m/user` | ", "| no failure |", "**slow:**", "**failed**", "it broke", "`m/a/testdata/fuzz/FuzzBreaks/", "go test fuzz v1", "`FuzzAlone`: nothing changed")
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

func TestInterruptHidesNoFailureOfAFuzzerThatHadEnded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Go keeps no input for a failure on one from f.Add.
	const seed = `package a
import "testing"
func FuzzSeed(f *testing.F) {
	f.Add("bad")
	f.Fuzz(func(t *testing.T, text string) { t.Error("it broke") })
}
`
	write(t, dir, map[string]string{"go.mod": module, "a/a.go": "package a\n", "a/a_test.go": seed, "b/b.go": "package b\n", "b/b_test.go": working})
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "first")
	path := filepath.Join(t.TempDir(), "report.md")
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	reader, writer := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, dir, options{each: time.Hour, report: path}, writer)
		writer.Close()
	}()
	next := false
	for lines := bufio.NewScanner(reader); lines.Scan(); {
		next = next || strings.HasPrefix(lines.Text(), "=== FuzzWorks ")
		if next && strings.HasPrefix(lines.Text(), "fuzz: elapsed") {
			interrupt()
		}
	}
	if err := <-ended; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "FuzzSeed") || strings.Contains(err.Error(), "FuzzWorks") {
		t.Errorf("the error is %v, want one about the interrupt and FuzzSeed", err)
	}
	checkReport(t, path, "The run was interrupted", "### `FuzzSeed` failed", "it broke", "| interrupted |")
}

func TestGoWarnsOfARunWithoutGuidanceInTheseWords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, map[string]string{"go.mod": module, "b/b.go": "package b\n", "b/b_test.go": working})
	binary := filepath.Join(t.TempDir(), "b.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", binary, "./b")
	build.Dir = dir
	if text, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	fuzz := exec.CommandContext(t.Context(), binary, "-test.run=^$", "-test.fuzz=^FuzzWorks$", "-test.fuzztime=10x", "-test.fuzzcachedir="+t.TempDir())
	fuzz.Dir = dir
	text, err := fuzz.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if got := newResult(fuzzer{}, string(text), nil).outcome(time.Second); got != unguided {
		t.Errorf("the outcome is %d, want %d:\n%s", got, unguided, text)
	}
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
	if got.elapsed != time.Minute || got.inputs != 6000 || got.newCode != 5 {
		t.Errorf("the result is %+v", got)
	}
	if got := newResult(fuzzer{}, "fuzz: elapsed: 1s, minimizing\n--- FAIL: FuzzX\n", errors.New("exit status 1")); got.failure() != "--- FAIL: FuzzX\n" {
		t.Errorf("the failure is %q", got.failure())
	}
}

func TestOutcomeIsTheSameInTheErrorAndTheReport(t *testing.T) {
	t.Parallel()
	const (
		enough  = "fuzz: elapsed: 1m0s, execs: 6000 (1/sec), new interesting: 5 (total: 9)\n"
		few     = "fuzz: elapsed: 1m0s, execs: 5999 (1/sec), new interesting: 5 (total: 9)\n"
		none    = "fuzz: elapsed: 1m0s, gathering baseline coverage: 3/9 completed\n"
		warning = "warning: the test binary was not built with coverage instrumentation, so fuzzing will run without coverage guidance and may be inefficient\n"
	)
	broke := errors.New("exit status 1")
	input := []failingInput{{"x", "y"}}
	for name, test := range map[string]struct {
		output                 string
		err                    error
		failing                []failingInput
		each                   time.Duration
		interrupted            bool
		verdict, failure, said string
	}{
		"enough inputs":                     {output: enough, each: longRun, verdict: "| no failure |"},
		"too few in a long run":             {output: few, each: longRun, verdict: "**proves nothing:**", failure: "proves nothing"},
		"too few in a short run":            {output: few, each: longRun - time.Second, verdict: "**slow:**", said: "is slow"},
		"no new inputs in a long run":       {output: none, each: longRun, verdict: "**proves nothing:**", failure: "proves nothing"},
		"no new inputs in a short run":      {output: none, each: time.Second, verdict: "**slow:**", said: "is slow"},
		"a failure before enough inputs":    {output: few, err: broke, failing: input, each: longRun, verdict: "**failed**", failure: "failed"},
		"a package that cannot be built":    {err: broke, each: longRun, verdict: "**failed**", failure: "failed"},
		"interrupted":                       {output: few, err: broke, each: longRun, interrupted: true, verdict: "| interrupted |"},
		"interrupted after a failing input": {output: few, err: broke, failing: input, each: longRun, interrupted: true, verdict: "**failed**", failure: "failed"},
		"no guidance in a long run":         {output: warning + enough, each: longRun, verdict: "**proves nothing:** the test binary", failure: "coverage instrumentation"},
		"no guidance in a short run":        {output: warning + enough, each: time.Second, verdict: "**proves nothing:** the test binary", failure: "coverage instrumentation"},
		"interrupted without guidance":      {output: warning + few, err: broke, each: longRun, interrupted: true, verdict: "**proves nothing:** the test binary", failure: "coverage instrumentation"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			one := newResult(fuzzer{name: "FuzzX", dir: "."}, test.output, test.err)
			one.failing, one.interrupted = test.failing, test.interrupted
			r := report{plan: plan{options: options{each: test.each}}, results: []result{one}}
			var said strings.Builder
			failure := ""
			if err := r.failures(&said); err != nil {
				failure = err.Error()
			}
			if (failure == "") != (test.failure == "") || !strings.Contains(failure, test.failure) {
				t.Errorf("the error is %q, want %q", failure, test.failure)
			}
			if (said.Len() == 0) != (test.said == "") || !strings.Contains(said.String(), test.said) {
				t.Errorf("the output is %q, want %q", &said, test.said)
			}
			if text := r.markdown(); !strings.Contains(text, test.verdict) || strings.Contains(text, "### `FuzzX` failed") != (test.failure == "failed") {
				t.Errorf("the report does not have %q, or a wrong section:\n%s", test.verdict, text)
			}
		})
	}
}

func TestReportHasAnOldInputOnlyIfTheFuzzerFailsOnIt(t *testing.T) {
	t.Parallel()
	dir, _ := newRepository(t)
	const kept = "a/testdata/fuzz/FuzzBreaks/"
	write(t, dir, map[string]string{
		"a/a.go": "package a\n", "a/a_test.go": failing,
		kept + "fails": "go test fuzz v1\nstring(\"an old input\")\n", kept + "passes": "go test fuzz v1\nstring(\"good\")\n",
	})
	path := filepath.Join(t.TempDir(), "report.md")
	if err := run(t.Context(), dir, options{each: time.Second, since: "main", report: path}, io.Discard); err == nil || !strings.Contains(err.Error(), "FuzzBreaks") {
		t.Errorf("the error is %v, want one about FuzzBreaks", err)
	}
	checkReport(t, path, "`m/"+kept+"fails`", `string("an old input")`)
	if text, _ := os.ReadFile(path); strings.Contains(string(text), "`m/"+kept+"passes`") {
		t.Errorf("the report has an input that did not fail:\n%s", text)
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
