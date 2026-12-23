package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/North-Lab/cadastre/internal/api"
	"github.com/North-Lab/cadastre/internal/bootstrap"
	"github.com/North-Lab/cadastre/internal/certificate"
	"github.com/North-Lab/cadastre/internal/cluster"
)

const (
	defaultBootstrapFile = "/etc/cadastre/bootstrap.toml"
	shutdownTimeout      = 10 * time.Second
)

func serveCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bootstrapFile := flags.String("bootstrap", defaultBootstrapFile, "the bootstrap `file`")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "cadastre serve: unexpected argument %q\n", flags.Arg(0))
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, *bootstrapFile, slog.New(slog.NewJSONHandler(stderr, nil))); err != nil {
		fmt.Fprintf(stderr, "cadastre: %v\n", err)
		return 1
	}
	return 0
}

func serve(ctx context.Context, bootstrapFile string, log *slog.Logger) (err error) {
	settings, err := bootstrap.Load(bootstrapFile)
	if err != nil {
		return err
	}
	certificates, err := certificate.Open(settings.API.CertificateFile, settings.API.PrivateKeyFile, log)
	if err != nil {
		return fmt.Errorf("api.certificate_file and api.private_key_file: %w", err)
	}

	// A start that fails here must not leave a cluster behind in data_dir.
	var listeners []net.Listener
	defer func() {
		for _, listener := range listeners {
			listener.Close()
		}
	}()
	for _, address := range settings.API.Listen {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return fmt.Errorf("api.listen: %w", err)
		}
		listeners = append(listeners, listener)
	}

	node, err := cluster.Open(settings.DataDir, settings.Node.ID, log)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, node.Close()) }()

	server := &http.Server{
		Handler:           api.New(api.Options{Node: node, Version: version(), EmergencyAdminHash: settings.EmergencyAdminHash}),
		TLSConfig:         &tls.Config{GetCertificate: certificates.Get},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}
	defer server.Close()
	stopped := make(chan error, len(listeners))
	for _, listener := range listeners {
		log.Info("API listening", "address", listener.Addr().String())
		go func() { stopped <- server.ServeTLS(listener, "", "") }()
	}

	go func() {
		if node.WaitForLeader(ctx) == nil {
			log.Info("node ready", "node", settings.Node.ID)
		}
	}()

	select {
	case err := <-stopped:
		return fmt.Errorf("the API stopped: %w", err)
	case <-ctx.Done():
	}
	log.Info("stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		log.Warn("closed API connections that were still busy", "error", err)
	}
	return nil
}
