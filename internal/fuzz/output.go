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
// prove anything. docs/fuzzing.md says why.
const minRate = 100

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

func (r result) triedTooFew() bool { return r.err == nil && r.rate() < minRate }

// names reports whether the fuzzer failed with an input that was there before.
func (r result) names(input string) bool {
	return r.err != nil && strings.Contains(r.output, r.name+"/"+input)
}

// failure is the part of the output that says what went wrong.
func (r result) failure() string {
	if start := strings.Index(r.output, "--- FAIL"); start >= 0 {
		return r.output[start:]
	}
	return progressForm.ReplaceAllString(r.output, "")
}
