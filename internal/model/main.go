// Command model checks the TLA+ models of the cluster with TLC.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// TLC 1.7.4. The files of a GitHub release can be replaced, so the checksum decides.
const (
	tlcURL      = "https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar"
	tlcChecksum = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
)

const passes = "No error has been found."

func main() {
	large := flag.Bool("large", false, "check the large configurations instead, which takes an hour or more")
	java := flag.String("java", "java", "the Java runtime")
	memory := flag.String("memory", "2g", "how much memory TLC can use, as for java -Xmx")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: go run ./internal/model [flags] [configuration ...]\nWith names, such as Nodes-changes, only those are checked, large or not.")
		flag.PrintDefaults()
	}
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := start(ctx, *java, *memory, *large, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func start(ctx context.Context, java, memory string, large bool, names []string) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	jar, err := fetch(ctx, filepath.Join(cache, "cadastre"), tlcURL, tlcChecksum)
	if err != nil {
		return fmt.Errorf("TLC: %w", err)
	}
	tlc := []string{java, "-XX:+UseParallelGC", "-Xmx" + memory, "-cp", jar, "tlc2.TLC", "-workers", "auto"}
	return run(ctx, "model", tlc, large, names, os.Stdout)
}

// fetch returns the path of the file with this checksum, and downloads it only once.
func fetch(ctx context.Context, dir, url, checksum string) (path string, err error) {
	path = filepath.Join(dir, checksum+".jar")
	content, err := os.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist)
	if missing {
		content, err = download(ctx, url)
	}
	if err != nil {
		return "", err
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != checksum {
		return "", fmt.Errorf("the checksum of %s is %x, not %s; if the file is in %s, delete it", url, sum, checksum, dir)
	}
	if !missing {
		return path, nil
	}
	return path, store(path, content)
}

func store(path string, content []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Another run can be reading it.
	temporary, err := os.CreateTemp(dir, "download-")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, err = temporary.Write(content)
	if err := errors.Join(err, temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func download(ctx context.Context, url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, response.Status)
	}
	return io.ReadAll(response.Body)
}

// configuration is a file such as Nodes-changes.cfg, for the module Nodes.
type configuration struct {
	name, module string
	// expect is what TLC must print. A model that cannot fail shows nothing.
	expect string
	// large is in the name, as in Nodes-large-fresh: too big for the check.
	large bool
}

func find(dir string) ([]configuration, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.cfg"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("%s has no configuration", dir)
	}
	var all []configuration
	for _, path := range paths {
		text, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(filepath.Base(path), ".cfg")
		module, _, _ := strings.Cut(name, "-")
		c := configuration{name: name, module: module, large: strings.Contains(name, "-large-")}
		for line := range strings.Lines(string(text)) {
			line = strings.TrimSpace(line)
			if expect, ok := strings.CutPrefix(line, `\* Expect: `); ok {
				c.expect = expect
			}
		}
		if c.expect == "" {
			return nil, fmt.Errorf(`%s has no line "\* Expect: " with what TLC must print`, path)
		}
		all = append(all, c)
	}
	return all, nil
}

func run(ctx context.Context, dir string, tlc []string, large bool, names []string, out io.Writer) error {
	all, err := find(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !slices.ContainsFunc(all, func(c configuration) bool { return c.name == name }) {
			return fmt.Errorf("there is no configuration %s", name)
		}
	}
	var failed error
	for _, c := range all {
		if len(names) == 0 && c.large != large || len(names) > 0 && !slices.Contains(names, c.name) {
			continue
		}
		fmt.Fprintf(out, "\n=== %s: %s\n", c.name, c.expect)
		started := time.Now()
		if err := c.check(ctx, dir, tlc, out); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", c.name, err))
			fmt.Fprintf(out, "FAILED: %v\n", err)
		}
		fmt.Fprintf(out, "took %s\n", time.Since(started).Round(time.Second))
		if ctx.Err() != nil {
			return errors.Join(failed, ctx.Err())
		}
	}
	return failed
}

func (c configuration) check(ctx context.Context, dir string, tlc []string, out io.Writer) error {
	states, err := os.MkdirTemp("", "tlc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(states)
	arguments := append(slices.Clone(tlc[1:]), "-metadir", states, "-config", c.name+".cfg", c.module+".tla")
	command := exec.CommandContext(ctx, tlc[0], arguments...)
	command.Dir = dir
	var printed bytes.Buffer
	command.Stdout, command.Stderr = &printed, &printed
	failure := command.Run()
	text := printed.String()
	// TLC ends with an error when it finds one, and with none otherwise.
	asExpected := strings.Contains(text, c.expect) && (failure == nil) == (c.expect == passes)
	if !asExpected {
		io.WriteString(out, text)
		return fmt.Errorf("TLC did not find what the configuration expects, which is %q (%v)", c.expect, failure)
	}
	for line := range strings.Lines(text) {
		if strings.Contains(line, "distinct states found") && !strings.HasPrefix(line, "Progress") {
			io.WriteString(out, line)
		}
	}
	return nil
}
