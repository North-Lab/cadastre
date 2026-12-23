package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/North-Lab/cadastre/internal/bootstrap"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/version"
)

const joinTimeout = 30 * time.Second

func joinCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre join", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bootstrapFile := flags.String("bootstrap", defaultBootstrapFile, "the bootstrap `file`")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "cadastre join: give the cluster.address of one node, such as 192.0.2.1:8444")
		return 2
	}
	id, err := join(*bootstrapFile, flags.Arg(0), stdin, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "cadastre join: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s joined the cluster. Start it with cadastre serve.\n", id)
	return 0
}

func join(bootstrapFile, address string, stdin io.Reader, prompt io.Writer) (id string, err error) {
	if parsed, err := netip.ParseAddrPort(address); err != nil || parsed.Addr().Zone() != "" {
		return "", fmt.Errorf("%q is not an IP address and port, such as 192.0.2.1:8444", address)
	}
	settings, err := bootstrap.Load(bootstrapFile)
	if err != nil {
		return "", err
	}
	if settings.Cluster.Address == "" {
		return "", errors.New("cluster.address: required, because the other nodes must reach this one")
	}
	secrets, err := sealed.NewBox(settings.EncryptionKey)
	if err != nil {
		return "", fmt.Errorf("encryption_key_file: %w", err)
	}
	token, err := readJoinToken(stdin, prompt)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), joinTimeout)
	defer cancel()
	return settings.Node.ID, cluster.Join(ctx, cluster.JoinOptions{
		DataDir: settings.DataDir, ID: settings.Node.ID, Secrets: secrets, Address: address, Token: token, Version: version.String(),
	})
}

// readJoinToken takes no argument for the token, because every user of the machine
// could read that.
func readJoinToken(stdin io.Reader, prompt io.Writer) (string, error) {
	if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		fmt.Fprint(prompt, "Join token: ")
		answer, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(prompt)
		return strings.TrimSpace(string(answer)), err
	}
	const longest = 1024
	input, err := io.ReadAll(io.LimitReader(stdin, longest))
	return strings.TrimSpace(string(input)), err
}
