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
	"net/netip"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/North-Lab/cadastre/internal/api"
	"github.com/North-Lab/cadastre/internal/blocklists"
	"github.com/North-Lab/cadastre/internal/bootstrap"
	"github.com/North-Lab/cadastre/internal/certificate"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/lookup"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/update"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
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
	var apiListeners []net.Listener
	var dnsListeners []*wire.Listener
	defer func() {
		for _, listener := range apiListeners {
			listener.Close()
		}
		for _, listener := range dnsListeners {
			listener.Close()
		}
	}()
	for _, address := range settings.API.Listen {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return fmt.Errorf("api.listen: %w", err)
		}
		apiListeners = append(apiListeners, listener)
	}
	for _, address := range settings.DNS.Listen {
		listener, err := wire.Listen(netip.MustParseAddrPort(address))
		if err != nil {
			return fmt.Errorf("dns.listen: %w", err)
		}
		dnsListeners = append(dnsListeners, listener)
	}

	secrets, err := sealed.NewBox(settings.EncryptionKey)
	if err != nil {
		return fmt.Errorf("encryption_key_file: %w", err)
	}
	node, err := cluster.Open(settings.DataDir, settings.Node.ID, secrets, log)
	if errors.Is(err, cluster.ErrOtherNode) {
		return fmt.Errorf("node.id: %w", err)
	}
	if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	defer func() { err = errors.Join(err, node.Close()) }()

	dnsContext, stopDNS := context.WithCancel(ctx)
	var loaded atomic.Pointer[loadedState]
	elsewhere := forward.New(dnsContext, forwardSettings{&loaded}, log)
	transport := lookup.Transport(ownResolver(&loaded, elsewhere))
	lists := blocklists.New(filepath.Join(settings.DataDir, "blocklists"), transport, log)

	server := &http.Server{
		Handler: api.New(api.Options{
			Node: node, Log: log, Version: version(), EmergencyAdminHash: settings.EmergencyAdminHash, Blocklists: lists, Transport: transport,
		}),
		TLSConfig:         &tls.Config{GetCertificate: certificates.Get},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}
	defer server.Close()
	stopped := make(chan error, len(apiListeners)+1)
	for _, listener := range apiListeners {
		log.Info("API listening", "address", listener.Addr().String())
		go func() { stopped <- fmt.Errorf("the API stopped: %w", server.ServeTLS(listener, "", "")) }()
	}

	var dns sync.WaitGroup
	defer dns.Wait()
	defer stopDNS()
	dns.Go(func() {
		if err := serveDNS(dnsContext, node, settings.Node.ID, dnsListeners, &loaded, elsewhere, lists, log); err != nil {
			stopped <- err
		}
	})

	select {
	case err := <-stopped:
		return err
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

// serveDNS answers queries until the context ends. It starts when the node has
// loaded its state. Until then queries wait, because an answer from half of
// the zones could be wrong.
func serveDNS(ctx context.Context, node *cluster.Node, nodeID string, listeners []*wire.Listener, loaded *atomic.Pointer[loadedState], elsewhere *forward.Answerer, lists *blocklists.Keeper, log *slog.Logger) error {
	if err := node.WaitUntilReady(ctx); ctx.Err() != nil {
		return nil
	} else if errors.Is(err, cluster.ErrWrongKey) {
		return fmt.Errorf("encryption_key_file: %w; start with the key that data_dir was written with", err)
	} else if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	zones, err := node.Zones()
	if err != nil {
		return err
	}
	settings, err := node.Settings()
	if err != nil {
		return err
	}
	filter, err := node.Filtering()
	if err != nil {
		return err
	}

	loaded.Store(&loadedState{zones, settings})
	defer lists.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Queries wait for this too, or blocked names would be answered at first.
	if err := lists.Start(ctx, filter); err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	handlers := wire.Handlers{
		Query:   query.Handler(settings, zones, filter, lists, elsewhere),
		Updates: update.New(settings, node, log),
	}
	stopped := make(chan error, len(listeners))
	for _, listener := range listeners {
		log.Info("DNS listening", "address", listener.Addr())
		go func() { stopped <- listener.Serve(ctx, handlers, log) }()
	}
	log.Info("node ready", "node", nodeID)
	for range listeners {
		err = errors.Join(err, <-stopped)
		stop()
	}
	return err
}

// loadedState is what the node's own part of answering needs. It keeps working from
// the last known state when a node stops at a change that it cannot read (ADR 0002).
type loadedState struct {
	zones    zones.Reader
	settings settings.Reader
}

// forwardSettings has no upstreams until the node has loaded its state.
type forwardSettings struct{ loaded *atomic.Pointer[loadedState] }

func (s forwardSettings) Route(name wire.Name) (domain wire.Name, servers []wire.Server) {
	if state := s.loaded.Load(); state != nil {
		return state.settings.Route(name)
	}
	return "", nil
}

func (s forwardSettings) Servers() []wire.Server {
	if state := s.loaded.Load(); state != nil {
		return state.settings.Servers()
	}
	return nil
}

func (s forwardSettings) MaxStaleAge() time.Duration {
	if state := s.loaded.Load(); state != nil {
		return state.settings.MaxStaleAge()
	}
	return 0
}

// ownResolver answers the node's own questions, once it has loaded its state.
func ownResolver(loaded *atomic.Pointer[loadedState], elsewhere *forward.Answerer) wire.Handler {
	return func(q wire.Query) wire.Response {
		if state := loaded.Load(); state != nil {
			return query.Unfiltered(state.zones, elsewhere)(q)
		}
		return wire.Response{Code: wire.ServerFailure}
	}
}
