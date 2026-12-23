// Command release builds the static Linux binaries of the server and the provider for
// every architecture that we support, into dist.
package main

import (
	"context"
	"debug/buildinfo"
	"debug/elf"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

type architecture struct {
	name    string
	machine elf.Machine
}

var (
	programs      = []string{"cadastre", "terraform-provider-cadastre"}
	architectures = []architecture{{"amd64", elf.EM_X86_64}, {"arm64", elf.EM_AARCH64}}
)

func main() {
	to := flag.String("to", "dist", "the `directory` for the binaries")
	flag.Parse()
	if flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *to, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, to string, out io.Writer) error {
	for _, architecture := range architectures {
		for _, program := range programs {
			path := filepath.Join(to, program+"_linux_"+architecture.name)
			if err := build(ctx, path, program, architecture.name); err != nil {
				return err
			}
			version, err := inspect(path, architecture.machine)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			fmt.Fprintln(out, path, version)
		}
	}
	return nil
}

func build(ctx context.Context, path, program, architecture string) error {
	// The version comes from Git, so a build that cannot read it has to fail.
	command := exec.CommandContext(ctx, "go", "build", "-buildvcs=true", "-trimpath", "-ldflags=-s -w", "-o", path,
		"github.com/North-Lab/cadastre/cmd/"+program)
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+architecture)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("building %s: %w\n%s", path, err, output)
	}
	return nil
}

// inspect returns the version of a binary that runs on this kind of machine without
// anything else installed.
func inspect(path string, machine elf.Machine) (version string, err error) {
	binary, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer binary.Close()
	if binary.Machine != machine {
		return "", fmt.Errorf("it is for %s, not %s", binary.Machine, machine)
	}
	for _, segment := range binary.Progs {
		if segment.Type == elf.PT_INTERP || segment.Type == elf.PT_DYNAMIC {
			return "", errors.New("it is not static")
		}
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(info.Main.Version, "v") {
		return "", fmt.Errorf("it has no version, but %q", info.Main.Version)
	}
	return info.Main.Version, nil
}
