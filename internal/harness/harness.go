// Package harness starts the real cadastre binary for tests, which then use it
// as clients do, over the network.
package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
)

// These only bound a hung process. No test waits for them when things work.
const (
	deadline     = 30 * time.Second
	exitDeadline = 15 * time.Second
)

var binaryPath string

// Main builds the binary once for a test package. Call it from TestMain.
func Main(m *testing.M) {
	os.Exit(buildAndRun(m))
}

func buildAndRun(m *testing.M) int {
	dir, err := os.MkdirTemp("", "cadastre-harness-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	binaryPath = filepath.Join(dir, "cadastre")
	if err := build(binaryPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func build(to string, flags ...string) error {
	args := append([]string{"build", "-buildvcs=false", "-o", to}, flags...)
	if out, err := exec.Command("go", append(args, "github.com/North-Lab/cadastre/cmd/cadastre")...).CombinedOutput(); err != nil {
		return fmt.Errorf("building cadastre: %w\n%s", err, out)
	}
	return nil
}

type Result struct {
	Code   int
	Stdout string
	Stderr string
}

func Run(t testing.TB, stdin string, args ...string) Result {
	t.Helper()
	return runIn(t, &Config{}, stdin, args...)
}

func runIn(t testing.TB, config *Config, stdin string, args ...string) Result {
	t.Helper()
	command := config.commandLine(args)
	return run(t, exitDeadline, func(cmd *exec.Cmd) { cmd.Stdin = strings.NewReader(stdin) }, command[0], command[1:]...)
}

// run fails the test if the program is missing or is still running at the
// limit, but not if it exits with an error.
func run(t testing.TB, limit time.Duration, prepare func(*exec.Cmd), program string, args ...string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	prepare(cmd)
	err := cmd.Run()
	command := strings.Join(append([]string{filepath.Base(program)}, args...), " ")
	if ctx.Err() != nil {
		t.Fatalf("%s was still running after %s\n%s%s", command, limit, stdout.String(), stderr.String())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running %s: %v", command, err)
	}
	return Result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

func (c *Config) command(args ...string) *exec.Cmd {
	command := c.commandLine(args)
	return exec.Command(command[0], command[1:]...)
}

func (c *Config) commandLine(args []string) []string {
	return slices.Concat(c.Prefix, []string{cmp.Or(c.binary, binaryPath)}, args)
}

// Command returns the binary's command for tests that need more control than Run gives.
func Command(args ...string) *exec.Cmd { return exec.Command(binaryPath, args...) }

type Node struct {
	Config *Config
	// Addresses change on a restart, because tests listen on port 0.
	Addresses []string
	Address   string
	// DNSAddresses take both UDP and TCP.
	DNSAddresses []string
	// MetricsAddresses is empty if the bootstrap file has none.
	MetricsAddresses []string
	// ClusterAddress is where other nodes reach it, if they can.
	ClusterAddress string

	t   testing.TB
	cmd *exec.Cmd
	log LogBuffer
	// reading is held while a test keeps the log from being read.
	reading sync.Mutex
	exited  chan struct{}
}

// Start runs a node and returns once it says it is ready. The test's failure
// output includes the node's log.
func Start(t testing.TB, config *Config) *Node {
	t.Helper()
	n := newNode(t, config)
	n.start()
	return n
}

// StartUnready runs a node and returns once its API listens.
func StartUnready(t testing.TB, config *Config) *Node {
	t.Helper()
	n := newNode(t, config)
	n.StartUnready()
	return n
}

func newNode(t testing.TB, config *Config) *Node {
	t.Helper()
	n := &Node{t: t, Config: config}
	t.Cleanup(func() {
		n.kill()
		if t.Failed() {
			t.Logf("log of node %s:\n%s", config.Path(""), n.log.String())
		}
	})
	return n
}

func (n *Node) start() { n.startUntil("node ready") }

// StartAgain starts a stopped node and returns once it is ready.
func (n *Node) StartAgain() {
	n.t.Helper()
	n.start()
}

// StartUnready starts a stopped node again and returns once its API listens.
// The node does not say yet where it listens for the rest, so it keeps its
// addresses for DNS and metrics.
func (n *Node) StartUnready() {
	n.t.Helper()
	dns, metrics := n.DNSAddresses, n.MetricsAddresses
	if len(dns) > 0 {
		n.Config.Set("dns.listen", dns)
	}
	if len(metrics) > 0 {
		n.Config.Set("metrics.listen", metrics)
	}
	n.startUntil("API listening")
	n.DNSAddresses, n.MetricsAddresses = dns, metrics
}

func (n *Node) startUntil(message string) {
	n.t.Helper()
	n.cmd = n.Config.command(slices.Concat([]string{"serve", "-bootstrap", n.Config.Write(n.t)}, n.Config.ServeFlags)...)
	n.cmd.Env = append(os.Environ(), n.Config.Env...)
	stderr, err := n.cmd.StderrPipe()
	if err != nil {
		n.t.Fatal(err)
	}
	start := n.cmd.Start
	if n.Config.start != nil {
		start = func() error { return n.Config.start(n.cmd) }
	}
	if err := start(); err != nil {
		n.t.Fatal(err)
	}
	n.exited = make(chan struct{})
	ready := make(chan listening, 1)
	go n.follow(stderr, message, ready)

	select {
	case at := <-ready:
		n.Addresses, n.DNSAddresses, n.MetricsAddresses = at.api, at.dns, at.metrics
		n.Address = n.Addresses[0]
		if at.cluster != "" {
			// The others know the node by this address, so it keeps it.
			n.Config.Set("cluster.address", at.cluster)
			n.ClusterAddress = at.cluster
		}
	case <-n.exited:
		n.t.Fatalf("the node exited before it was ready: %s", n.cmd.ProcessState)
	case <-time.After(deadline):
		n.t.Fatalf("the node was not ready after %s", deadline)
	}
}

type listening struct {
	api, dns, metrics []string
	cluster           string
}

func (n *Node) follow(stderr io.Reader, message string, ready chan<- listening) {
	defer close(n.exited)
	var at listening
	lines := bufio.NewReader(stderr)
	for {
		line, err := lines.ReadBytes('\n')
		n.reading.Lock()
		n.log.Write(line)
		n.reading.Unlock()
		var event struct{ Msg, Address string }
		if json.Unmarshal(line, &event) == nil {
			switch event.Msg {
			case "API listening":
				at.api = append(at.api, event.Address)
			case "cluster listening":
				at.cluster = event.Address
			case "DNS listening":
				at.dns = append(at.dns, event.Address)
			case "metrics listening":
				at.metrics = append(at.metrics, event.Address)
			}
			if event.Msg == message {
				select {
				case ready <- at:
				default:
				}
			}
		}
		if err != nil {
			break
		}
	}
	n.cmd.Wait()
}

// Stop ends the node as a service manager does and fails the test if it does
// not exit cleanly.
func (n *Node) Stop() {
	n.t.Helper()
	n.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-n.exited:
	case <-time.After(deadline):
		n.t.Fatalf("the node was still running %s after SIGTERM", deadline)
	}
	if code := n.cmd.ProcessState.ExitCode(); code != 0 {
		n.t.Fatalf("the node exited with %s", n.cmd.ProcessState)
	}
}

func (n *Node) Restart() {
	n.t.Helper()
	n.Stop()
	n.start()
}

// Kill ends the node without a chance to clean up.
func (n *Node) Kill() { n.kill() }

// RequireExit waits until the node stops by itself, and returns its exit code.
func (n *Node) RequireExit() int {
	n.t.Helper()
	select {
	case <-n.exited:
	case <-time.After(deadline):
		n.t.Fatalf("the node was still running after %s", deadline)
	}
	return n.cmd.ProcessState.ExitCode()
}

func (n *Node) kill() {
	if n.exited == nil {
		return
	}
	n.cmd.Process.Kill()
	<-n.exited
}

// StopAndReadLog returns the whole log, which only a node that has stopped has written.
func (n *Node) StopAndReadLog() string {
	n.t.Helper()
	n.Stop()
	return n.log.String()
}

func (n *Node) dnsHostAndPort() (host, port string) {
	n.t.Helper()
	host, port, err := net.SplitHostPort(n.DNSAddresses[0])
	if err != nil {
		n.t.Fatal(err)
	}
	return host, port
}

func (n *Node) URL() string { return "https://" + n.Address }

// HTTPClient trusts the certificate that the node's bootstrap file names now, which is
// for 127.0.0.1 wherever the node listens. It opens a new connection for every request.
func (n *Node) HTTPClient() *http.Client {
	n.t.Helper()
	return n.httpClient(&http.Transport{DisableKeepAlives: true})
}

// PersistentHTTPClient is an HTTPClient that keeps up to so many idle connections
// for its next requests, as tools do.
func (n *Node) PersistentHTTPClient(connections int) *http.Client {
	n.t.Helper()
	web := n.httpClient(&http.Transport{MaxIdleConnsPerHost: connections})
	n.t.Cleanup(web.CloseIdleConnections)
	return web
}

func (n *Node) httpClient(transport *http.Transport) *http.Client {
	n.t.Helper()
	certificate, err := os.ReadFile(n.Config.Path("tls.crt"))
	if err != nil {
		n.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		n.t.Fatal("no certificate in tls.crt")
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	transport.DialContext = n.Config.dial
	return &http.Client{Timeout: deadline, Transport: transport}
}

// StopReadingLog leaves the node's standard error unread, as a stuck log
// collector does, until the returned function is called. The test must call it.
func (n *Node) StopReadingLog() (resume func()) {
	n.reading.Lock()
	return sync.OnceFunc(n.reading.Unlock)
}

// Log is what the node has logged so far.
func (n *Node) Log() string { return n.log.String() }

// RequireLogged waits for the text, because the log arrives through a pipe.
func (n *Node) RequireLogged(text string) {
	n.t.Helper()
	n.log.Require(n.t, text)
}

// Client is the generated API client without credentials.
func (n *Node) Client(options ...client.ClientOption) *client.ClientWithResponses {
	n.t.Helper()
	c, err := client.NewClientWithResponses(n.URL(), append([]client.ClientOption{client.WithHTTPClient(n.HTTPClient())}, options...)...)
	if err != nil {
		n.t.Fatal(err)
	}
	return c
}

// AdminClient is the generated API client, acting as the emergency admin.
func (n *Node) AdminClient() *client.ClientWithResponses {
	n.t.Helper()
	return n.Client(WithPassword(AdminUser, AdminPassword))
}

func WithPassword(user, password string) client.ClientOption {
	return client.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
		r.SetBasicAuth(user, password)
		return nil
	})
}

func WithToken(token string) client.ClientOption {
	return client.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+token)
		return nil
	})
}

// PID is the ID of the node's process, which a restart changes.
func (n *Node) PID() int { return n.cmd.Process.Pid }
