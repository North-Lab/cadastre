// Command fuzz finds the fuzzers of the module, and runs all of them or those that a
// branch affects, one after the other or at the same time.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	var o options
	flag.DurationVar(&o.each, "each", 0, "how long each fuzzer runs, such as 30s or 2h")
	flag.StringVar(&o.since, "since", "", "run only the fuzzers of code that changed since the merge base with this `ref`, such as origin/main")
	flag.BoolVar(&o.together, "together", false, "run the fuzzers at the same time, and share the processors between them")
	flag.StringVar(&o.report, "report", "", "write a report in Markdown to this `file`")
	flag.BoolVar(&o.list, "list", false, "only say which fuzzers would run")
	flag.Parse()
	if o.each <= 0 && !o.list || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, ".", o, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type options struct {
	each     time.Duration
	since    string
	together bool
	report   string
	list     bool
}

type fuzzer struct{ importPath, dir, name string }

func (f fuzzer) String() string { return f.name + " in " + f.importPath }

// inputs is where Go keeps what made the fuzzer fail.
func (f fuzzer) inputs() string { return filepath.Join(f.dir, "testdata", "fuzz", f.name) }

func run(ctx context.Context, dir string, o options, out io.Writer) error {
	dir, err := moduleRoot(ctx, dir)
	if err != nil {
		return err
	}
	all, err := find(ctx, dir)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return errors.New("there is no fuzzer")
	}
	done := report{options: o, chosen: selection{run: all}, processors: runtime.GOMAXPROCS(0)}
	if o.since != "" || o.report != "" {
		if done.tree, err = readTree(ctx, dir, o.since); err != nil {
			return err
		}
	}
	if o.since != "" {
		if done.chosen, err = choose(ctx, dir, done.tree, all); err != nil {
			return err
		}
	}
	if o.list {
		for _, f := range done.chosen.run {
			fmt.Fprintln(out, f)
		}
		return nil
	}
	var failed error
	if len(done.chosen.run) == 0 {
		fmt.Fprintf(out, "There is nothing to run: no fuzzer is built from what changed since %s.\n", o.since)
	} else {
		if err := announce(ctx, done, out); err != nil {
			return err
		}
		if done.results, failed = runAll(ctx, dir, done, out); ctx.Err() != nil {
			done.interrupted = true
			failed = errors.Join(failed, ctx.Err())
		}
	}
	if o.report != "" {
		if err := os.WriteFile(o.report, []byte(done.markdown()), 0o644); err != nil {
			return errors.Join(failed, err)
		}
		fmt.Fprintf(out, "\nThe report is in %s.\n", o.report)
	}
	return failed
}

func moduleRoot(ctx context.Context, dir string) (string, error) {
	command := exec.CommandContext(ctx, "go", "env", "GOMOD")
	command.Dir = dir
	file, err := command.Output()
	if err != nil {
		return "", err
	}
	root, name := filepath.Split(strings.TrimSpace(string(file)))
	if name != "go.mod" {
		return "", errors.New("this is not in a Go module")
	}
	return filepath.Clean(root), nil
}

func announce(ctx context.Context, r report, out io.Writer) error {
	cache, err := exec.CommandContext(ctx, "go", "env", "GOCACHE").Output()
	if err != nil {
		return err
	}
	how := ""
	if r.together {
		how = ", all at once"
	}
	fmt.Fprintf(out, "%d fuzzers run for %s each%s.\nAn input that fails is kept in testdata/fuzz of the package: commit it with the fix.\n"+
		"Inputs that reach new code are kept in %s, where the next run goes on from them.\n",
		len(r.chosen.run), r.each, how, filepath.Join(strings.TrimSpace(string(cache)), "fuzz"))
	for _, left := range r.chosen.leftOut {
		fmt.Fprintf(out, "%s is left out: %s.\n", left.fuzzer, left.reason)
	}
	return nil
}

// runAll returns the results of the fuzzers that ran, and what went wrong in them.
func runAll(ctx context.Context, dir string, r report, out io.Writer) (results []result, failed error) {
	fuzzers := r.chosen.run
	if r.together {
		build(ctx, dir, fuzzers)
		results = make([]result, len(fuzzers))
		var console sync.Mutex
		var running sync.WaitGroup
		for i, f := range fuzzers {
			running.Go(func() {
				lines := &prefixed{prefix: f.name + " | ", to: out, console: &console}
				results[i] = f.run(ctx, dir, r.each, share(r.processors, len(fuzzers), i), lines)
				lines.flush()
			})
		}
		running.Wait()
	} else {
		for _, f := range fuzzers {
			fmt.Fprintf(out, "\n=== %s\n", f)
			results = append(results, f.run(ctx, dir, r.each, r.processors, out))
			if ctx.Err() != nil {
				break
			}
		}
	}
	for _, result := range results {
		switch {
		case ctx.Err() != nil && len(result.failing) == 0:
		case result.err != nil:
			failed = errors.Join(failed, fmt.Errorf("%s failed: %w", result.fuzzer, result.err))
		case result.triedTooFew():
			failed = errors.Join(failed, fmt.Errorf("%s proves nothing: it tried only %d inputs in %s, and needs %d a second",
				result.fuzzer, result.inputs, result.elapsed, minRate))
		}
	}
	return results, failed
}

// share is how many of the processors the fuzzer with this index gets.
func share(processors, fuzzers, index int) int {
	workers := processors / fuzzers
	if index < processors%fuzzers {
		workers++
	}
	return max(workers, 1)
}

// build fills Go's cache, or every fuzzer would build the same packages at the same
// time. A package that cannot be built says so when its fuzzers run.
func build(ctx context.Context, dir string, fuzzers []fuzzer) {
	var built []string
	for _, f := range fuzzers {
		if slices.Contains(built, f.importPath) {
			continue
		}
		built = append(built, f.importPath)
		compile := exec.CommandContext(ctx, "go", "test", "-c", "-o", os.DevNull, "-fuzz", "^"+f.name+"$", f.importPath)
		compile.Dir = dir
		compile.Run()
	}
}

// find reads the test files instead of asking their binaries, which would all
// have to be built for that.
func find(ctx context.Context, dir string) (fuzzers []fuzzer, err error) {
	packages, err := list(ctx, dir, "./...")
	if err != nil {
		return nil, err
	}
	for _, p := range packages {
		for _, name := range slices.Concat(p.TestGoFiles, p.XTestGoFiles) {
			file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			for _, declaration := range file.Decls {
				if f, ok := declaration.(*ast.FuncDecl); ok && f.Recv == nil && strings.HasPrefix(f.Name.Name, "Fuzz") {
					fuzzers = append(fuzzers, fuzzer{p.ImportPath, p.Dir, f.Name.Name})
				}
			}
		}
	}
	return fuzzers, nil
}

type goPackage struct {
	ImportPath, Dir           string
	TestGoFiles, XTestGoFiles []string
}

func list(ctx context.Context, dir string, arguments ...string) (packages []goPackage, err error) {
	command := exec.CommandContext(ctx, "go", append([]string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}, arguments...)...)
	command.Dir, command.Stderr = dir, os.Stderr
	text, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	for decoder := json.NewDecoder(bytes.NewReader(text)); decoder.More(); {
		var p goPackage
		if err := decoder.Decode(&p); err != nil {
			return nil, err
		}
		packages = append(packages, p)
	}
	return packages, nil
}

// maxMinimize is short, because Go only makes one input smaller in that time, and most
// inputs of a fuzzer whose code runs in several goroutines seem to reach new code.
const maxMinimize = 5 * time.Second

func (f fuzzer) run(ctx context.Context, dir string, each time.Duration, workers int, out io.Writer) result {
	before, _ := filepath.Glob(filepath.Join(f.inputs(), "*"))
	minimize := min(max(each/30, time.Second), maxMinimize)
	test := exec.CommandContext(ctx, "go", "test", "-run", "^$", "-fuzz", "^"+f.name+"$", "-fuzztime", each.String(),
		"-fuzzminimizetime", minimize.String(), "-parallel", strconv.Itoa(workers), "-timeout", "0", f.importPath)
	var output bytes.Buffer
	both := io.MultiWriter(out, &output)
	test.Dir, test.Stdout, test.Stderr = dir, both, both
	// Go keeps a failing input when it is interrupted, but not when it is killed.
	// The go command leaves an interrupt to the processes that it started, as if it came
	// from a terminal, so all of them must get it.
	test.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	test.Cancel = func() error { return syscall.Kill(-test.Process.Pid, syscall.SIGINT) }
	test.WaitDelay = time.Minute
	err := test.Run()
	done := newResult(f, output.String(), err)
	after, _ := filepath.Glob(filepath.Join(f.inputs(), "*"))
	for _, path := range after {
		if slices.Contains(before, path) && !done.names(filepath.Base(path)) {
			continue
		}
		// Where a check runs, the file is gone afterwards, but the output is not.
		input, readErr := os.ReadFile(path)
		if readErr != nil {
			done.err = errors.Join(err, readErr)
			return done
		}
		fmt.Fprintf(out, "%s has:\n%s\n", path, input)
		done.failing = append(done.failing, failingInput{path, string(input)})
	}
	return done
}
