package main

import (
	"fmt"
	"io"
	"os"

	"github.com/North-Lab/cadastre/internal/version"
)

const usage = `usage: cadastre COMMAND

  serve [-bootstrap FILE] [-no-new-cluster]
                           run a node; an empty data_dir becomes a new cluster,
                           or ends it with exit code 3 with -no-new-cluster;
                           exit code 4 means that the node was removed, and 5
                           that this version is too old or too new for its
                           cluster
  join [-bootstrap FILE] ADDRESS
                           make this machine a new node of the cluster that the
                           node at ADDRESS belongs to; reads the join token
  snapshot                 take a snapshot on the node that you are logged in to
  restore [-bootstrap FILE] SNAPSHOT
                           make this machine the first node of a new cluster
                           with everything in the snapshot, a file; needs an
                           empty data_dir and the old encryption key
  hash-password            read the emergency admin's password and print its hash
  login [-url ADDRESS] [-ca-certificate-file FILE]
                           log in with the identity provider
  status                   show the node, and who you are logged in as
  logout                   end the session
  replay -old ADDRESS -new ADDRESS FILE...
                           ask two DNS servers captured queries, and report
                           the answers that differ
  version                  print the version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "serve" {
		return serveCommand(args[1:], stderr)
	}
	if len(args) > 0 && args[0] == "join" {
		return joinCommand(args[1:], stdin, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "restore" {
		return restoreCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "login" {
		return loginCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "replay" {
		return replayCommand(args[1:], stdout, stderr)
	}
	if len(args) == 1 {
		switch args[0] {
		case "hash-password":
			return hashPasswordCommand(stdin, stdout, stderr)
		case "status":
			return statusCommand(stdout, stderr)
		case "snapshot":
			return snapshotCommand(stdout, stderr)
		case "logout":
			return logoutCommand(stdout, stderr)
		case "version":
			fmt.Fprintln(stdout, "cadastre", version.String())
			return 0
		}
	}
	fmt.Fprint(stderr, usage)
	return 2
}
