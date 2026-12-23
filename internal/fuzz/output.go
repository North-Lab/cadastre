package main

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// progressInterval is how often a fuzzer that runs beside others says how far it is. Go
// says it every three seconds, which would bury everything else.
const progressInterval = time.Minute

var progressForm = regexp.MustCompile(`(?m)^fuzz: elapsed: (\S+), (?:execs: (\d+) .*?new interesting: (\d+))?`)

// prefixed writes whole lines, each with the name of the fuzzer that it is from.
type prefixed struct {
	prefix  string
	to      io.Writer
	console *sync.Mutex
	partial []byte
	// progressAt is when the last line about the progress was written.
	progressAt time.Time
}

func (p *prefixed) Write(text []byte) (int, error) {
	p.partial = append(p.partial, text...)
	for {
		line, rest, found := bytes.Cut(p.partial, []byte("\n"))
		if !found {
			return len(text), nil
		}
		if err := p.write(line); err != nil {
			return 0, err
		}
		p.partial = rest
	}
}

func (p *prefixed) write(line []byte) error {
	if progressForm.Match(line) {
		if time.Since(p.progressAt) < progressInterval {
			return nil
		}
		p.progressAt = time.Now()
	}
	p.console.Lock()
	defer p.console.Unlock()
	_, err := io.WriteString(p.to, p.prefix+string(line)+"\n")
	return err
}

func (p *prefixed) flush() {
	if len(p.partial) > 0 {
		p.write(p.partial)
		p.partial = nil
	}
}

// minRate is how many inputs a second a fuzzer must try, on average, for its run to
// prove anything. A run shorter than longRun is only marked, because a busy machine can
// be the reason. docs/fuzzing.md says more.
const (
	minRate = 100
	longRun = 5 * time.Minute
)

type failingInput struct{ path, text string }

// result is what became of one fuzzer.
type result struct {
	fuzzer
	// elapsed, inputs and newCode are what Go said last. newCode counts the inputs that
	// reached code which none before had reached.
	elapsed         time.Duration
	inputs, newCode int
	err             error
	output          string
	failing         []failingInput
	// interrupted is not set for a fuzzer that ended before the run was interrupted.
	interrupted bool
}

func newResult(f fuzzer, output string, err error) result {
	r := result{fuzzer: f, err: err, output: output}
	for _, said := range progressForm.FindAllStringSubmatch(output, -1) {
		r.elapsed, _ = time.ParseDuration(said[1])
		if said[2] != "" {
			r.inputs, _ = strconv.Atoi(said[2])
			r.newCode, _ = strconv.Atoi(said[3])
		}
	}
	return r
}

func (r result) rate() float64 { return float64(r.inputs) / max(r.elapsed.Seconds(), 1) }

// unguidedWarning is from Go, which then only tries random inputs and succeeds.
const unguidedWarning = "the test binary was not built with coverage instrumentation"

type outcome int

const (
	passed outcome = iota
	failed
	interrupted
	// slow means that the run is too short to fail for it.
	slow
	provesNothing
	unguided
)

// outcome alone decides what became of the fuzzer, for the exit status and the report.
func (r result) outcome(each time.Duration) outcome {
	switch {
	case len(r.failing) > 0 || r.err != nil && !r.interrupted:
		return failed
	case strings.Contains(r.output, unguidedWarning):
		return unguided
	case r.interrupted:
		return interrupted
	case r.rate() >= minRate:
		return passed
	case each < longRun:
		return slow
	default:
		return provesNothing
	}
}

// failedOn reports whether the fuzzer failed with this input, which can be an old one.
func (r result) failedOn(input string) bool {
	return r.err != nil && strings.Contains(r.output, r.name+"/"+input)
}

// failure is the part of the output that says what went wrong.
func (r result) failure() string {
	if start := strings.Index(r.output, "--- FAIL"); start >= 0 {
		return r.output[start:]
	}
	return progressForm.ReplaceAllString(r.output, "")
}
