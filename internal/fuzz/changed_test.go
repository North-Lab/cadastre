package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func gitIn(t *testing.T, dir string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=x", "-c", "user.email=x@example.com", "-c", "commit.gpgsign=false"}, arguments...)...)
	command.Dir = dir
	text, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v\n%s", arguments, err, text)
	}
	return strings.TrimSpace(string(text))
}

const fuzzesNothing = "import \"testing\"\nfunc FuzzIt(f *testing.F) { f.Fuzz(func(*testing.T, []byte) {}) }\n"

// newRepository has two fuzzers: that of user imports shared, and that of alone nothing.
// The module is not at the root. Its main branch has gone on since the branch began.
func newRepository(t *testing.T) (module, base string) {
	t.Helper()
	root := t.TempDir()
	write(t, root, map[string]string{
		"README.md": "x", "m/go.mod": "module example\n\ngo 1.27\n", "m/.chainguard/ci.yaml": "packages: [go-1.27]\n",
		"m/shared/shared.go": "package shared\n", "m/shared/shared_test.go": "package shared\n", "m/shared/part/moved.txt": "a file that is long enough to be found again\n",
		"m/user/user.go": "package user\nimport _ \"example/shared\"\n", "m/user/user_test.go": "package user_test\n" + fuzzesNothing,
		"m/alone/alone.go": "package alone\n", "m/alone/alone_test.go": "package alone\n" + strings.Replace(fuzzesNothing, "FuzzIt", "FuzzAlone", 1),
	})
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "base")
	base = gitIn(t, root, "rev-parse", "HEAD")
	gitIn(t, root, "checkout", "-qb", "work")
	gitIn(t, root, "checkout", "-q", "main")
	write(t, root, map[string]string{"m/alone/alone.go": "package alone\n\nvar Later int\n"})
	gitIn(t, root, "commit", "-qam", "later")
	gitIn(t, root, "checkout", "-q", "work")
	return filepath.Join(root, "m"), base
}

func TestOnlyFuzzersOfWhatChangedAreChosen(t *testing.T) {
	t.Parallel()
	all := []string{"FuzzAlone", "FuzzIt"}
	for name, test := range map[string]struct {
		files map[string]string
		moved [2]string
		want  []string
	}{
		"nothing":                         {},
		"a document":                      {files: map[string]string{"../README.md": "y", "notes.txt": "y"}},
		"the fuzzer's package":            {files: map[string]string{"alone/alone.go": "package alone\n\nvar x int\n"}, want: []string{"FuzzAlone"}},
		"a package that it imports":       {files: map[string]string{"shared/new.go": "package shared\n"}, want: []string{"FuzzIt"}},
		"another file of that package":    {files: map[string]string{"shared/part/new.txt": "y"}, want: []string{"FuzzIt"}},
		"a file that left that package":   {moved: [2]string{"shared/part/moved.txt", "moved.txt"}, want: []string{"FuzzIt"}},
		"only the tests of that package":  {files: map[string]string{"shared/shared_test.go": "package shared\n\n", "shared/testdata/x": "y"}},
		"the fuzzer itself":               {files: map[string]string{"user/user_test.go": "package user_test\n\n" + fuzzesNothing}, want: []string{"FuzzIt"}},
		"an input of the fuzzer":          {files: map[string]string{"user/testdata/fuzz/FuzzIt/ä\n1": "y"}, want: []string{"FuzzIt"}},
		"go.mod":                          {files: map[string]string{"go.mod": "module example\n\ngo 1.27.0\n"}, want: all},
		"go.sum":                          {files: map[string]string{"go.sum": "\n"}, want: all},
		"flake.lock":                      {files: map[string]string{"flake.lock": "{}\n"}, want: all},
		"the go.mod of another module":    {files: map[string]string{"other/go.mod": "module other\n"}},
		"the Go version of the checks":    {files: map[string]string{".chainguard/ci.yaml": "packages: [go-1.28]\n"}, want: all},
		"something else in the same file": {files: map[string]string{".chainguard/ci.yaml": "packages: [git, go-1.27]\n"}},
		"a new file with the Go version":  {files: map[string]string{"nix/package.nix": "go = go_1_27;\n"}, want: all},
	} {
		for _, committed := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", committed"}[committed], func(t *testing.T) {
				t.Parallel()
				dir, base := newRepository(t)
				write(t, dir, test.files)
				if test.moved[0] != "" {
					if err := os.Rename(filepath.Join(dir, test.moved[0]), filepath.Join(dir, test.moved[1])); err != nil {
						t.Fatal(err)
					}
				}
				if committed {
					gitIn(t, dir, "add", "-A", "..")
					gitIn(t, dir, "commit", "--allow-empty", "-qm", "work")
				}
				tree, err := readTree(t.Context(), dir, "main")
				if err != nil {
					t.Fatal(err)
				}
				if tree.base != base {
					t.Errorf("the base is %s, want the merge base %s", tree.base, base)
				}
				fuzzers, err := find(t.Context(), dir)
				if err != nil {
					t.Fatal(err)
				}
				got, err := choose(t.Context(), dir, tree, fuzzers)
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, f := range got.run {
					names = append(names, f.name)
				}
				slices.Sort(names)
				if !slices.Equal(names, test.want) || len(got.run)+len(got.leftOut) != len(fuzzers) {
					t.Errorf("%q run and %d are left out, want %q to run", names, len(got.leftOut), test.want)
				}
			})
		}
	}
}

func TestOnlyAFileThatTheBaseLacksIsNew(t *testing.T) {
	t.Parallel()
	dir, base := newRepository(t)
	at := tree{root: filepath.Dir(dir), base: base}
	if text, err := at.atBase(t.Context(), "m/new.txt"); err != nil || text != "" {
		t.Errorf("a new file had %q, %v", text, err)
	}
	if text, err := at.atBase(t.Context(), "m/.chainguard/ci.yaml"); err != nil || text != "packages: [go-1.27]\n" {
		t.Errorf("an old file had %q, %v", text, err)
	}
	at.base = "no-such-commit"
	if _, err := at.atBase(t.Context(), "m/.chainguard/ci.yaml"); err == nil {
		t.Error("a failure of git is taken for a new file")
	}
}

func TestNothingToRunSucceedsAndHasAReport(t *testing.T) {
	t.Parallel()
	dir, base := newRepository(t)
	path := filepath.Join(t.TempDir(), "report.md")
	var out strings.Builder
	if err := run(t.Context(), dir, options{each: time.Second, since: "main", report: path}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to run") {
		t.Errorf("the output is %s", &out)
	}
	checkReport(t, path, base, "nothing, because", "`FuzzAlone`: nothing changed", "`FuzzIt`: nothing changed")
}

func TestListRunsNothing(t *testing.T) {
	t.Parallel()
	dir, _ := newRepository(t)
	write(t, dir, map[string]string{"alone/alone_test.go": "package alone\n" + strings.Replace(failing, "package a", "", 1)})
	var out strings.Builder
	if err := run(t.Context(), dir, options{since: "main", list: true}, &out); err != nil || out.String() != "FuzzBreaks in example/alone\n" {
		t.Errorf("the error is %v, and the output\n%s", err, &out)
	}
}

func TestAFolderOfTheModuleDoesNotHideChangesElsewhere(t *testing.T) {
	t.Parallel()
	dir, _ := newRepository(t)
	write(t, dir, map[string]string{"shared/new.go": "package shared\n"})
	var out strings.Builder
	if err := run(t.Context(), filepath.Join(dir, "user"), options{since: "main", list: true}, &out); err != nil || out.String() != "FuzzIt in example/user\n" {
		t.Errorf("the error is %v, and the output\n%s", err, &out)
	}
}

func TestUnknownRefIsAnError(t *testing.T) {
	t.Parallel()
	dir, _ := newRepository(t)
	if err := run(t.Context(), dir, options{each: time.Second, since: "no-such-ref"}, &strings.Builder{}); err == nil {
		t.Error("a ref that does not exist is taken for no change")
	}
}
