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
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/North-Lab/cadastre/internal/api"
	"github.com/North-Lab/cadastre/internal/blocklists"
	"github.com/North-Lab/cadastre/internal/bootstrap"
	"github.com/North-Lab/cadastre/internal/bounded"
	"github.com/North-Lab/cadastre/internal/certificate"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/lookup"
	"github.com/North-Lab/cadastre/internal/metrics"
	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/querylog"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/snapshots"
	"github.com/North-Lab/cadastre/internal/update"
	"github.com/North-Lab/cadastre/internal/version"
	"github.com/North-Lab/cadastre/internal/vrrp"
	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	defaultBootstrapFile = "/etc/cadastre/bootstrap.toml"
	shutdownTimeout      = 10 * time.Second
	writeTimeout         = 30 * time.Second
	// flushTimeout is how long a stopping node waits for whatever reads its log.
	flushTimeout = time.Second
	// snapshotTimeout is how long a stopping node waits for a snapshot to be written.
	snapshotTimeout = 5 * time.Second

	// These exit codes tell a service manager not to start the node again by itself.
	notInACluster      = 3
	removedFromCluster = 4
	versionTooOld      = 5
)

func serveCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bootstrapFile := flags.String("bootstrap", defaultBootstrapFile, "the bootstrap `file`")
	noNewCluster := flags.Bool("no-new-cluster", false, "end with exit code 3 instead of making a new cluster when data_dir is empty")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "cadastre serve: unexpected argument %q\n", flags.Arg(0))
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	lines := logs.NewWriter(stderr)
	defer lines.Close(flushTimeout)
	log := slog.New(slog.NewJSONHandler(lines, nil))
	// Libraries that log by themselves use this one.
	slog.SetDefault(log)
	err := serve(ctx, *bootstrapFile, *noNewCluster, stderr, lines, log)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, cluster.ErrNoCluster):
		log.Warn("the node does not run yet, because it is in no cluster; use cadastre join or cadastre restore, then start it again")
		return notInACluster
	case errors.Is(err, cluster.ErrRemoved):
		log.Error("the node cannot run", "error", err)
		return removedFromCluster
	case errors.Is(err, cluster.ErrTooOld):
		log.Error("the node cannot run", "error", err)
		return versionTooOld
	default:
		log.Error("the node cannot run", "error", err)
		return 1
	}
}

func serve(ctx context.Context, bootstrapFile string, noNewCluster bool, stderr io.Writer, lines *logs.Writer, log *slog.Logger) (err error) {
	settings, err := bootstrap.Load(bootstrapFile)
	if err != nil {
		return err
	}
	certificates, err := certificate.Open(settings.API.CertificateFile, settings.API.PrivateKeyFile, log)
	if err != nil {
		return fmt.Errorf("api.certificate_file and api.private_key_file: %w", err)
	}

	// A start that fails here must not leave a cluster behind in data_dir.
	var apiListeners, metricsListeners []net.Listener
	var dnsListeners []*wire.Listener
	defer func() {
		for _, listener := range slices.Concat(apiListeners, metricsListeners) {
			listener.Close()
		}
		for _, listener := range dnsListeners {
			listener.Close()
		}
	}()
	if apiListeners, err = listen(settings.API.Listen, log); err != nil {
		return fmt.Errorf("api.listen: %w", err)
	}
	if metricsListeners, err = listen(settings.Metrics.Listen, log); err != nil {
		return fmt.Errorf("metrics.listen: %w", err)
	}
	for _, address := range settings.DNS.Listen {
		listener, err := wire.Listen(netip.MustParseAddrPort(address))
		if err != nil {
			return fmt.Errorf("dns.listen: %w", err)
		}
		dnsListeners = append(dnsListeners, listener)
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
	stream := events.NewStream()
	defer stream.Close(flushTimeout)
	node, err := cluster.Open(cluster.Options{
		DataDir: settings.DataDir, ID: settings.Node.ID, Secrets: secrets, Events: stream, Log: log, Listener: clusterListener, NoNewCluster: noNewCluster, Version: version.String(),
	})
	if err != nil {
		return startError(err)
	}
	defer func() { err = errors.Join(err, node.Close()) }()

	var own ownResolver
	transport := lookup.Transport(own.answer)
	virtualIPs := vrrp.New(log)
	lists := blocklists.New(filepath.Join(settings.DataDir, "blocklists"), transport, log)

	saved := snapshots.New(snapshots.Options{
		Directory: settings.Snapshots.Directory, NodeID: settings.Node.ID, Version: version.String(), Source: node, Log: log,
	})

	server := &http.Server{
		Handler: api.New(api.Options{
			Node: node, Log: log, Version: version.String(), EmergencyAdminHash: settings.EmergencyAdminHash, Blocklists: lists, VirtualIPs: virtualIPs, Snapshots: saved, Transport: transport,
		}),
		TLSConfig:         &tls.Config{GetCertificate: certificates.Get},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}
	defer server.Close()
	stopped := make(chan error, len(apiListeners)+len(metricsListeners)+1)
	for _, listener := range apiListeners {
		log.Info("API listening", "address", listener.Addr().String())
		go func() { stopped <- fmt.Errorf("the API stopped: %w", server.ServeTLS(listener, "", "")) }()
	}

	metricsServer, forwarding := serveMetrics(metricsListeners, stopped, metrics.Sources{
		Node: node, Blocklists: lists, Snapshots: saved, Events: stream, Log: lines, Version: version.String(), VirtualIPs: virtualIPs,
	}, log)
	defer metricsServer.Close()

	working, stopWorking := context.WithCancel(ctx)
	ready := make(chan struct{})
	scheduleEnded := followSnapshotSchedule(working, ready, node, saved)
	defer waitForSnapshot(scheduleEnded, saved.Directory, log)
	formatsEnded := make(chan struct{})
	go func() {
		defer close(formatsEnded)
		node.FollowFormats(working, saved)
	}()
	defer waitForSnapshot(formatsEnded, saved.Directory, log)
	var dns sync.WaitGroup
	defer dns.Wait()
	defer stopWorking()
	dns.Go(func() {
		// Each call of WaitUntilReady does the loading, so only this one waits with it.
		if err := node.WaitUntilReady(working); working.Err() != nil {
			return
		} else if err != nil {
			stopped <- startError(err)
			return
		}
		close(ready)
		service := &dnsService{
			node: node, nodeID: settings.Node.ID, listeners: dnsListeners, own: &own, lists: lists,
			virtualIPs: virtualIPs, virtualIPInterface: settings.VirtualIP.Interface,
			events: stream, forwarding: forwarding, queryLog: stderr, log: log,
		}
		if err := service.serve(working); err != nil {
			stopped <- err
		}
	})

	select {
	case err := <-stopped:
		return err
	case <-node.Removed():
		stopWorking()
		stopServing(server, log)
		return errRemoved
	case err := <-node.Refused():
		stopWorking()
		stopServing(server, log)
		return startError(err)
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
	case errors.Is(err, cluster.ErrWrongFormat):
		return err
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

// serveMetrics reports to stopped when the server stops. The function that it
// returns is to be told what asks the upstreams. Without listeners, nothing is
// collected.
func serveMetrics(listeners []net.Listener, stopped chan<- error, sources metrics.Sources, log *slog.Logger) (*http.Server, func(*forward.Answerer)) {
	if len(listeners) == 0 {
		return &http.Server{}, func(*forward.Answerer) {}
	}
	collected := metrics.New(sources)
	server := &http.Server{
		Handler:           collected.Handler(log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}
	for _, listener := range listeners {
		log.Info("metrics listening", "address", listener.Addr().String())
		go func() { stopped <- fmt.Errorf("the metrics stopped: %w", server.Serve(listener)) }()
	}
	return server, collected.Forwarding
}

// followSnapshotSchedule takes the scheduled snapshots from when the node is ready until
// the context ends. The channel closes when no snapshot is being written.
func followSnapshotSchedule(ctx context.Context, ready <-chan struct{}, node *cluster.Node, saved *snapshots.Keeper) (ended <-chan struct{}) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
		if settings, err := node.Settings(); err == nil {
			saved.Run(ctx, settings.SnapshotSchedule)
		}
	}()
	return done
}

// waitForSnapshot gives up after a while, because the directory can be on a server that
// is gone. A snapshot that is not finished has no name yet, so nothing uses it.
func waitForSnapshot(ended <-chan struct{}, directory string, log *slog.Logger) {
	select {
	case <-ended:
	case <-time.After(snapshotTimeout):
		log.Warn("a snapshot was abandoned, because the node stops and its directory does not respond", "directory", directory)
	}
}

func listen(addresses []string, log *slog.Logger) (listeners []net.Listener, err error) {
	for _, address := range addresses {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return listeners, err
		}
		listeners = append(listeners, bounded.NewListener(bounded.WithWriteTimeout(listener, writeTimeout), log))
	}
	return listeners, nil
}

// dnsService is how this node answers DNS, on its own addresses and on virtual IPs.
type dnsService struct {
	node      *cluster.Node
	nodeID    string
	listeners []*wire.Listener
	own       *ownResolver
	lists     *blocklists.Keeper
	events    *events.Stream
	// forwarding is told what asks the upstreams, once there is one.
	forwarding func(*forward.Answerer)
	queryLog   io.Writer
	log        *slog.Logger

	virtualIPs         *vrrp.Manager
	virtualIPInterface string
	// handlers are there once the node has loaded its state.
	handlers     wire.Handlers
	onVirtualIPs sync.WaitGroup
}

// serve answers queries until the context ends. The node has to be ready. Until then
// queries wait, because an answer from half of the zones could be wrong.
func (s *dnsService) serve(ctx context.Context) error {
	node := s.node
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

	querylog.Start(s.events, settings, s.queryLog)
	defer s.lists.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// The node answers until it has handed over its virtual IPs.
	serving, stopServing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopServing()
	elsewhere := forward.New(serving, settings, s.events, s.log)
	s.forwarding(elsewhere)
	s.own.start(query.Unfiltered(zones, elsewhere))
	// Queries wait for this too, or blocked names would be answered at first.
	if err := s.lists.Start(ctx, filter); err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	s.handlers = wire.Handlers{
		Query:     query.Handler(settings, zones, filter, s.lists, elsewhere),
		Updates:   update.New(settings, node, s.log),
		Transfers: update.NewTransferrer(settings, node, s.log),
		Answered:  s.publish,
	}
	stopped := make(chan error, len(s.listeners))
	for _, listener := range s.listeners {
		s.log.Info("DNS listening", "address", listener.Addr())
		go func() { stopped <- listener.Serve(serving, s.handlers, s.log) }()
	}
	s.virtualIPs.Start(ctx, vrrp.Options{
		NodeID: s.nodeID, Interface: s.virtualIPInterface, Source: addresses,
		Servers: s.selfCheckAddresses(), Ask: checkSelf,
		Serve: func(address netip.Addr) ([]netip.AddrPort, func(), error) {
			return s.serveAlso(serving, address)
		},
		Leader:     func() string { return node.Status().LeaderID },
		StateFault: node.StateFault,
	})
	go func() {
		s.virtualIPs.Wait()
		stopServing()
	}()
	s.log.Info("node ready", "node", s.nodeID)
	for range s.listeners {
		err = errors.Join(err, <-stopped)
		stop()
	}
	s.virtualIPs.Wait()
	s.onVirtualIPs.Wait()
	return err
}

// publish leaves out what the node asks itself, which no client asked.
func (s *dnsService) publish(a wire.Answered) {
	if a.Name != query.SelfCheck {
		s.events.Publish(a)
	}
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
