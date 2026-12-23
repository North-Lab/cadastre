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
	"github.com/North-Lab/cadastre/internal/update"
	"github.com/North-Lab/cadastre/internal/vrrp"
	"github.com/North-Lab/cadastre/internal/wire"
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
	dnsService := &dnsService{log: log}
	defer func() {
		for _, listener := range apiListeners {
			listener.Close()
		}
		for _, listener := range dnsService.listeners {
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
		dnsService.listeners = append(dnsService.listeners, listener)
	}

	var clusterListener net.Listener
	if address := settings.Cluster.Address; address != "" {
		if clusterListener, err = net.Listen("tcp", address); err != nil {
			return fmt.Errorf("cluster.address: %w", err)
		}
		defer clusterListener.Close()
		log.Info("cluster listening", "address", clusterListener.Addr().String())
	}

	secrets, err := sealed.NewBox(settings.EncryptionKey)
	if err != nil {
		return fmt.Errorf("encryption_key_file: %w", err)
	}
	node, err := cluster.Open(cluster.Options{
		DataDir: settings.DataDir, ID: settings.Node.ID, Secrets: secrets, Log: log, Listener: clusterListener,
	})
	if err != nil {
		return startError(err)
	}
	defer func() { err = errors.Join(err, node.Close()) }()

	var own ownResolver
	transport := lookup.Transport(own.answer)
	virtualIPs := vrrp.New(log)
	lists := blocklists.New(filepath.Join(settings.DataDir, "blocklists"), transport, log)

	server := &http.Server{
		Handler: api.New(api.Options{
			Node: node, Log: log, Version: version(), EmergencyAdminHash: settings.EmergencyAdminHash, Blocklists: lists, VirtualIPs: virtualIPs, Transport: transport,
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

	dnsContext, stopDNS := context.WithCancel(ctx)
	var dns sync.WaitGroup
	defer dns.Wait()
	defer stopDNS()
	dns.Go(func() {
		if err := serveDNS(dnsContext, node, settings, dnsService, &own, lists, virtualIPs); err != nil {
			stopped <- err
		}
	})

	select {
	case err := <-stopped:
		return err
	case <-node.Removed():
		stopDNS()
		stopServing(server, log)
		return errRemoved
	case <-ctx.Done():
	}
	log.Info("stopping")
	stopServing(server, log)
	return nil
}

var errRemoved = fmt.Errorf("%w; to bring it back, empty data_dir and join with a new join token", cluster.ErrRemoved)

// startError names the setting that is at fault.
func startError(err error) error {
	switch {
	case errors.Is(err, cluster.ErrRemoved):
		return errRemoved
	case errors.Is(err, cluster.ErrOtherNode):
		return fmt.Errorf("node.id: %w", err)
	case errors.Is(err, cluster.ErrNoAddress):
		return fmt.Errorf("cluster.address: %w", err)
	case errors.Is(err, cluster.ErrWrongKey):
		return fmt.Errorf("encryption_key_file: %w; start with the key that data_dir was written with", err)
	default:
		return fmt.Errorf("data_dir: %w", err)
	}
}

func stopServing(server *http.Server, log *slog.Logger) {
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		log.Warn("closed API connections that were still busy", "error", err)
	}
}

// serveDNS answers queries until the context ends. It starts when the node has
// loaded its state. Until then queries wait, because an answer from half of
// the zones could be wrong.
func serveDNS(ctx context.Context, node *cluster.Node, local *bootstrap.File, service *dnsService, own *ownResolver, lists *blocklists.Keeper, virtualIPs *vrrp.Manager) error {
	log := service.log
	if err := node.WaitUntilReady(ctx); ctx.Err() != nil {
		return nil
	} else if err != nil {
		return startError(err)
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

	addresses, err := node.VirtualIPs()
	if err != nil {
		return err
	}

	defer lists.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// The node answers until it has handed over its virtual IPs.
	serving, stopServing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopServing()
	elsewhere := forward.New(serving, settings, log)
	own.start(query.Unfiltered(zones, elsewhere))
	// Queries wait for this too, or blocked names would be answered at first.
	if err := lists.Start(ctx, filter); err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	service.handlers = wire.Handlers{
		Query:     query.Handler(settings, zones, filter, lists, elsewhere),
		Updates:   update.New(settings, node, log),
		Transfers: update.NewTransferrer(settings, node, log),
	}
	stopped := make(chan error, len(service.listeners))
	for _, listener := range service.listeners {
		log.Info("DNS listening", "address", listener.Addr())
		go func() { stopped <- listener.Serve(serving, service.handlers, log) }()
	}
	virtualIPs.Start(ctx, vrrp.Options{
		NodeID: local.Node.ID, Interface: local.VirtualIP.Interface, Source: addresses,
		Servers: service.selfCheckAddresses(), Ask: checkSelf,
		Serve: func(address netip.Addr) ([]netip.AddrPort, func(), error) {
			return service.serveAlso(serving, address)
		},
		Leader:  func() string { return node.Status().LeaderID },
		Stopped: node.StateFault,
	})
	go func() {
		virtualIPs.Wait()
		stopServing()
	}()
	log.Info("node ready", "node", local.Node.ID)
	for range service.listeners {
		err = errors.Join(err, <-stopped)
		stop()
	}
	virtualIPs.Wait()
	service.onVirtualIPs.Wait()
	return err
}

// ownResolver answers the node's own questions. It keeps working from the last known
// state when a node stops at a change that it cannot read (ADR 0002).
type ownResolver struct{ handler atomic.Pointer[wire.Handler] }

func (r *ownResolver) start(handler wire.Handler) { r.handler.Store(&handler) }

// answer fails until the node has loaded its state.
func (r *ownResolver) answer(q wire.Query) wire.Response {
	if handler := r.handler.Load(); handler != nil {
		return (*handler)(q)
	}
	return wire.Response{Code: wire.ServerFailure}
}
