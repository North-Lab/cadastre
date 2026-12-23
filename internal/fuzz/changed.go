package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// tree is the working tree, and what it is compared with.
type tree struct {
	root, commit string
	// changed is whether the working tree has more than the commit.
	changed bool
	// base is the merge base, or empty without a ref to compare with.
	base string
}

type selection struct {
	run     []fuzzer
	leftOut []leftOut
	// whyAll is empty unless something changed that affects every fuzzer.
	whyAll string
}

type leftOut struct {
	fuzzer
	reason string
}

func git(ctx context.Context, dir string, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", arguments...)
	command.Dir, command.Stderr = dir, os.Stderr
	text, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(arguments, " "), err)
	}
	return string(text), nil
}

func readTree(ctx context.Context, dir, since string) (t tree, err error) {
	line := func(arguments ...string) string {
		if err != nil {
			return ""
		}
		var text string
		text, err = git(ctx, dir, arguments...)
		return strings.TrimSpace(text)
	}
	t.root = line("rev-parse", "--show-toplevel")
	t.commit = line("rev-parse", "HEAD")
	t.changed = line("status", "--porcelain") != ""
	if since != "" {
		t.base = line("merge-base", "--", since, "HEAD")
	}
	return t, err
}

// changedFiles includes what is not committed yet. The paths begin at the root.
func (t tree) changedFiles(ctx context.Context) ([]string, error) {
	// A file that moved changes the package that it left, too.
	tracked, err := git(ctx, t.root, "diff", "--name-only", "--no-renames", "-z", t.base)
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, t.root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(tracked+untracked, func(r rune) bool { return r == 0 }), nil
}

// goVersions finds the version of Go in the files outside go.mod that choose one.
var goVersions = map[string]*regexp.Regexp{
	".chainguard/ci.yaml": regexp.MustCompile(`\bgo-1\.\d+`),
	"nix/package.nix":     regexp.MustCompile(`\bgo_1_\d+`),
}

// affectsAll returns why a change to the file affects every fuzzer, or nothing. The
// module is the path of its directory from the root.
func (t tree) affectsAll(ctx context.Context, module, file string) (string, error) {
	inModule, err := filepath.Rel(module, file)
	if err != nil {
		return "", err
	}
	switch inModule {
	// The lock chooses the patch release of Go that builds what is shipped.
	case "go.mod", "go.sum", "flake.lock":
		return inModule + " changed", nil
	}
	version, ok := goVersions[filepath.ToSlash(inModule)]
	if !ok {
		return "", nil
	}
	now, err := os.ReadFile(filepath.Join(t.root, file))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	before, err := t.atBase(ctx, filepath.ToSlash(file))
	if err != nil {
		return "", err
	}
	if !slices.Equal(version.FindAllString(before, -1), version.FindAllString(string(now), -1)) {
		return "the Go version in " + inModule + " changed", nil
	}
	return "", nil
}

// atBase returns what the file had at the base, or nothing if it is a new one.
func (t tree) atBase(ctx context.Context, file string) (string, error) {
	found, err := git(ctx, t.root, "ls-tree", "--name-only", t.base, "--", file)
	if err != nil || found == "" {
		return "", err
	}
	return git(ctx, t.root, "show", t.base+":"+file)
}

// choose leaves out each fuzzer whose test binary is the same as at the base.
func choose(ctx context.Context, dir string, t tree, all []fuzzer) (selection, error) {
	files, err := t.changedFiles(ctx)
	if err != nil {
		return selection{}, err
	}
	module, err := t.path(dir)
	if err != nil {
		return selection{}, err
	}
	for _, file := range files {
		if why, err := t.affectsAll(ctx, module, file); err != nil || why != "" {
			return selection{run: all, whyAll: why}, err
		}
	}
	packages, err := list(ctx, dir, "./...")
	if err != nil {
		return selection{}, err
	}
	built, tested, err := t.changedPackages(packages, files)
	if err != nil {
		return selection{}, err
	}
	var chosen selection
	affected := map[string]bool{}
	for _, f := range all {
		if _, known := affected[f.importPath]; !known {
			needed, err := list(ctx, dir, "-deps", "-test", f.importPath)
			if err != nil {
				return selection{}, err
			}
			affected[f.importPath] = tested[f.dir] || slices.ContainsFunc(needed, func(p goPackage) bool { return built[p.Dir] })
		}
		if affected[f.importPath] {
			chosen.run = append(chosen.run, f)
		} else {
			chosen.leftOut = append(chosen.leftOut, leftOut{f, "nothing changed in the packages that it is built from"})
		}
	}
	return chosen, nil
}

// path is where a directory is from the root.
func (t tree) path(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// Git says where the root really is, and Go does not.
	if absolute, err = filepath.EvalSymlinks(absolute); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(t.root)
	if err != nil {
		return "", err
	}
	return filepath.Rel(root, absolute)
}

// changedPackages returns the directories of the packages that changed for everyone who
// imports them, and of those that changed only for their own tests. A file that is in no
// package's directory, such as test data, belongs to the package above it.
func (t tree) changedPackages(packages []goPackage, files []string) (built, tested map[string]bool, err error) {
	dirs := map[string]string{}
	for _, p := range packages {
		path, err := t.path(p.Dir)
		if err != nil {
			return nil, nil, err
		}
		dirs[path] = p.Dir
	}
	built, tested = map[string]bool{}, map[string]bool{}
	for _, file := range files {
		above := filepath.Dir(filepath.FromSlash(file))
		for dirs[above] == "" && above != "." {
			above = filepath.Dir(above)
		}
		dir, ok := dirs[above]
		if !ok {
			continue
		}
		inPackage := strings.TrimPrefix(file, filepath.ToSlash(above)+"/")
		if strings.HasSuffix(file, "_test.go") || strings.HasPrefix(inPackage, "testdata/") {
			tested[dir] = true
		} else {
			built[dir] = true
		}
	}
	return built, tested, nil
}
