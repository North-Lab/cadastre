// Command fuzz finds every fuzzer of the module and runs one after the other.
package main

import (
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
	"slices"
	"strings"
	"time"
)

func main() {
	each := flag.Duration("each", 0, "how long each fuzzer runs, such as 30s or 2h")
	flag.Parse()
	if *each <= 0 || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, ".", *each, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type fuzzer struct{ importPath, dir, name string }

// inputs is where Go keeps what made the fuzzer fail.
func (f fuzzer) inputs() string { return filepath.Join(f.dir, "testdata", "fuzz", f.name) }

func run(ctx context.Context, dir string, each time.Duration, out io.Writer) error {
	fuzzers, err := find(ctx, dir)
	if err != nil {
		return err
	}
	if len(fuzzers) == 0 {
		return errors.New("there is no fuzzer")
	}
	cache, err := exec.CommandContext(ctx, "go", "env", "GOCACHE").Output()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%d fuzzers run for %s each.\nAn input that fails is kept in testdata/fuzz of the package: commit it with the fix.\n"+
		"Inputs that reach new code are kept in %s, where the next run goes on from them.\n",
		len(fuzzers), each, filepath.Join(strings.TrimSpace(string(cache)), "fuzz"))
	var failed error
	for _, f := range fuzzers {
		fmt.Fprintf(out, "\n=== %s in %s\n", f.name, f.importPath)
		if err := f.run(ctx, dir, each, out); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s in %s failed: %w", f.name, f.importPath, err))
		}
		if ctx.Err() != nil {
			return errors.Join(failed, ctx.Err())
		}
	}
	return failed
}

// find reads the test files instead of asking their binaries, which would all
// have to be built for that.
func find(ctx context.Context, dir string) (fuzzers []fuzzer, err error) {
	list := exec.CommandContext(ctx, "go", "list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles", "./...")
	list.Dir, list.Stderr = dir, os.Stderr
	text, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	for packages := json.NewDecoder(strings.NewReader(string(text))); packages.More(); {
		var p struct {
			ImportPath, Dir           string
			TestGoFiles, XTestGoFiles []string
		}
		if err := packages.Decode(&p); err != nil {
			return nil, err
		}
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

func (f fuzzer) run(ctx context.Context, dir string, each time.Duration, out io.Writer) error {
	before, _ := filepath.Glob(filepath.Join(f.inputs(), "*"))
	// Go would spend up to a minute on making one input smaller, and fuzz nothing meanwhile.
	minimize := min(max(each/30, time.Second), time.Minute)
	test := exec.CommandContext(ctx, "go", "test", "-run", "^$", "-fuzz", "^"+f.name+"$", "-fuzztime", each.String(),
		"-fuzzminimizetime", minimize.String(), "-timeout", "0", f.importPath)
	test.Dir, test.Stdout, test.Stderr = dir, out, out
	// Go keeps a failing input when it is interrupted, but not when it is killed.
	test.Cancel = func() error { return test.Process.Signal(os.Interrupt) }
	test.WaitDelay = time.Minute
	err := test.Run()
	after, _ := filepath.Glob(filepath.Join(f.inputs(), "*"))
	for _, path := range after {
		if slices.Contains(before, path) {
			continue
		}
		// Where a check runs, the file is gone afterwards, but the output is not.
		input, readErr := os.ReadFile(path)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		fmt.Fprintf(out, "%s has:\n%s\n", path, input)
	}
	return err
}
