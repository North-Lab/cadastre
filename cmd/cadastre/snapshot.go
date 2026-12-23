package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/North-Lab/cadastre/internal/bootstrap"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/snapshots"
)

func snapshotCommand(stdout, stderr io.Writer) int {
	return exitCode(stderr, "snapshot", takeSnapshot(context.Background(), stdout))
}

func takeSnapshot(ctx context.Context, stdout io.Writer) error {
	saved, err := loadSession()
	if err != nil {
		return err
	}
	api, err := saved.connect()
	if err != nil {
		return err
	}
	taken, err := api.TakeSnapshotWithResponse(ctx)
	if err != nil {
		return err
	}
	if taken.ApplicationproblemJSON401 != nil {
		return errSessionEnded
	}
	if taken.JSON201 == nil {
		return refusal(taken.HTTPResponse, taken.ApplicationproblemJSON403, taken.ApplicationproblemJSON409, taken.ApplicationproblemJSON500, taken.ApplicationproblemJSON503)
	}
	fmt.Fprintf(stdout, "%s took the snapshot %s\n", taken.JSON201.NodeId, taken.JSON201.Name)
	return nil
}

func restoreCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre restore", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bootstrapFile := flags.String("bootstrap", defaultBootstrapFile, "the bootstrap `file`")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "cadastre restore: give the file of one snapshot")
		return 2
	}
	return exitCode(stderr, "restore", restore(*bootstrapFile, flags.Arg(0), stdout))
}

func restore(bootstrapFile, file string, stdout io.Writer) error {
	settings, err := bootstrap.Load(bootstrapFile)
	if err != nil {
		return err
	}
	secrets, err := sealed.NewBox(settings.EncryptionKey)
	if err != nil {
		return fmt.Errorf("encryption_key_file: %w", err)
	}
	header, state, err := snapshots.Read(file)
	if err != nil {
		return fmt.Errorf("the snapshot %s cannot be restored: %w", file, err)
	}
	err = cluster.Restore(cluster.RestoreOptions{DataDir: settings.DataDir, ID: settings.Node.ID, Secrets: secrets, TakenAt: header.TakenAt}, bytes.NewReader(state))
	switch {
	case errors.Is(err, cluster.ErrUnreadable):
		return fmt.Errorf("the snapshot %s cannot be restored: %w; Cadastre %s took it, so use that version or a newer one", file, err, header.Version)
	case errors.Is(err, cluster.ErrWrongKey):
		return fmt.Errorf("encryption_key_file: %w; the secrets in a snapshot stay encrypted, so restoring it needs the encryption key of the cluster that it is from", err)
	case err != nil:
		return fmt.Errorf("data_dir: %w", err)
	}
	fmt.Fprintf(stdout, `%s is now the only node of a new cluster, with what %s had at %s.
Start it with cadastre serve. Nodes of the old cluster cannot connect to it: stop them, and join each one again with an empty data_dir and a new join token.
`, settings.Node.ID, header.NodeID, header.TakenAt.Format("2006-01-02 15:04:05 MST"))
	return nil
}
