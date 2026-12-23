package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

// A comment on GitHub has room for 65536 characters, and every fuzzer can fail.
const (
	maxFailure = 2500
	maxInput   = 1500
)

// report is what someone who did not see the run needs to know of it.
type report struct {
	plan
	results     []result
	interrupted bool
}

func (r report) markdown() string {
	var b strings.Builder
	line := func(format string, values ...any) { fmt.Fprintf(&b, format+"\n", values...) }
	line("## Fuzzing\n")
	line("- **Commit:** %s%s", r.commit, map[bool]string{true: ", with changes that are not committed"}[r.changed])
	if r.base == "" {
		line("- **Base:** none, so every fuzzer runs")
	} else {
		line("- **Base:** %s, the merge base with `%s`", r.base, r.since)
	}
	line("- **Machine:** %d processors, %s/%s, %s", r.processors, runtime.GOOS, runtime.GOARCH, runtime.Version())
	if len(r.chosen.run) == 0 {
		line("- **Run:** nothing, because no fuzzer is built from what changed")
	} else {
		how := "one after the other"
		if r.together {
			how = "all at once"
		}
		line("- **Run:** %d of %d fuzzers for %s each, %s", len(r.chosen.run), len(r.chosen.run)+len(r.chosen.leftOut), r.each, how)
		if r.chosen.whyAll != "" {
			line("- **Every fuzzer runs,** because %s", r.chosen.whyAll)
		}
	}
	if r.interrupted {
		line("\n**The run was interrupted, so it proves nothing.**")
	}
	if len(r.results) > 0 {
		line("\n| Fuzzer | Package | Ran for | Inputs | Inputs a second | Inputs that reached new code | Result |\n|---|---|--:|--:|--:|--:|---|")
	}
	for _, result := range r.results {
		line("| `%s` | `%s` | %s | %d | %.0f | %d | %s |", result.name, r.relative(result.dir), result.elapsed, result.inputs, result.rate(), result.newCode, r.verdict(result))
	}
	for _, result := range r.results {
		if result.outcome(r.each) == failed {
			line("\n### `%s` failed\n\n%s", result.name, fenced(shortened(r.withoutHome(result.failure()), maxFailure)))
		}
		for _, input := range result.failing {
			line("\n`%s`:\n\n%s", r.relative(input.path), fenced(shortened(input.text, maxInput)))
		}
	}
	if len(r.chosen.leftOut) > 0 {
		line("\nLeft out:\n")
	}
	for _, left := range r.chosen.leftOut {
		line("- `%s`: %s", left.name, whyLeftOut)
	}
	return b.String()
}

// withoutHome shortens the paths of this machine, which are nobody else's business.
func (r report) withoutHome(text string) string {
	text = strings.ReplaceAll(text, r.root+string(filepath.Separator), "")
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		text = strings.ReplaceAll(text, home+string(filepath.Separator), "~/")
	}
	return text
}

func (r report) verdict(of result) string {
	switch of.outcome(r.each) {
	case failed:
		return "**failed**"
	case interrupted:
		return "interrupted"
	case slow:
		return fmt.Sprintf("no failure, but **slow:** fewer than %d inputs a second", minRate)
	case unguided:
		return "**proves nothing:** " + unguidedWarning
	case provesNothing:
		return fmt.Sprintf("**proves nothing:** fewer than %d inputs a second", minRate)
	default:
		return "no failure"
	}
}

// failures says what makes the run fail, and writes what is only worth a look.
func (r report) failures(out io.Writer) (all error) {
	for _, one := range r.results {
		tried := fmt.Sprintf("it tried only %d inputs in %s, and needs %d a second", one.inputs, one.elapsed, minRate)
		switch one.outcome(r.each) {
		case failed:
			all = errors.Join(all, fmt.Errorf("%s failed: %w", one.fuzzer, one.err))
		case slow:
			fmt.Fprintf(out, "\n%s is slow: %s. A run of %s or more would fail.\n", one.fuzzer, tried, longRun)
		case unguided:
			all = errors.Join(all, fmt.Errorf("%s proves nothing: %s", one.fuzzer, unguidedWarning))
		case provesNothing:
			all = errors.Join(all, fmt.Errorf("%s proves nothing: %s", one.fuzzer, tried))
		}
	}
	return all
}

func (r report) relative(path string) string {
	inTree, err := r.path(path)
	if err != nil {
		return filepath.Base(path)
	}
	return filepath.ToSlash(inTree)
}

func shortened(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	for !utf8.RuneStart(text[limit]) {
		limit--
	}
	return fmt.Sprintf("%s\n... and %d bytes more", text[:limit], len(text)-limit)
}

var backticks = regexp.MustCompile("`+")

// fenced makes a block of code that the text cannot end.
func fenced(text string) string {
	fence := "```"
	for _, run := range backticks.FindAllString(text, -1) {
		if len(run) >= len(fence) {
			fence = run + "`"
		}
	}
	return fence + "\n" + text + "\n" + fence
}
