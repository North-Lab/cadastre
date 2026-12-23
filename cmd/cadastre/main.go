package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

const usage = `usage: cadastre COMMAND

  serve [-bootstrap FILE]  run a node
  hash-password            read the emergency admin's password and print its hash
  version                  print the version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "serve" {
		return serveCommand(args[1:], stderr)
	}
	if len(args) == 1 {
		switch args[0] {
		case "hash-password":
			return hashPasswordCommand(stdin, stdout, stderr)
		case "version":
			fmt.Fprintln(stdout, "cadastre", version())
			return 0
		}
	}
	fmt.Fprint(stderr, usage)
	return 2
}

func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(unknown version)"
	}
	return info.Main.Version
}
