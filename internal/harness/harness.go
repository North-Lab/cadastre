// Package harness starts the real cadastre binary for tests, which then use it
// as clients do, over the network.
package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
)

// deadline only bounds a hung process. No test waits for it when things work.
const deadline = 30 * time.Second

var binary string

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
	binary = filepath.Join(dir, "cadastre")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, "github.com/North-Lab/cadastre/cmd/cadastre")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building cadastre: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

type Result struct {
	Code   int
	Stdout string
	Stderr string
}

// Run runs the binary until it exits by itself.
func Run(t testing.TB, stdin string, args ...string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("cadastre %s was still running after %s\n%s", strings.Join(args, " "), deadline, stderr.String())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return Result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

// Command returns the binary's command for tests that need more control than Run gives.
func Command(args ...string) *exec.Cmd { return exec.Command(binary, args...) }

// Node is one running cadastre process.
type Node struct {
	Config *Config
	// Addresses are where the API listens, as host:port. They change on a restart.
	Addresses []string
	// Address is the first of Addresses.
	Address string

	t      testing.TB
	cmd    *exec.Cmd
	log    logBuffer
	exited chan struct{}
}

// Start runs a node and returns once it says it is ready. The test's failure
// output includes the node's log.
func Start(t testing.TB, config *Config) *Node {
	t.Helper()
	n := &Node{t: t, Config: config}
	t.Cleanup(func() {
		n.kill()
		if t.Failed() {
			t.Logf("log of node %s:\n%s", config.Path(""), n.log.String())
		}
	})
	n.start()
	return n
}

func (n *Node) start() {
	n.t.Helper()
	n.cmd = Command("serve", "-bootstrap", n.Config.Write(n.t))
	stderr, err := n.cmd.StderrPipe()
	if err != nil {
		n.t.Fatal(err)
	}
	if err := n.cmd.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.exited = make(chan struct{})
	ready := make(chan []string, 1)
	go n.follow(stderr, ready)

	select {
	case n.Addresses = <-ready:
		n.Address = n.Addresses[0]
	case <-n.exited:
		n.t.Fatalf("the node exited before it was ready: %s", n.cmd.ProcessState)
	case <-time.After(deadline):
		n.t.Fatalf("the node was not ready after %s", deadline)
	}
}

func (n *Node) follow(stderr io.Reader, ready chan<- []string) {
	defer close(n.exited)
	var addresses []string
	lines := bufio.NewReader(stderr)
	for {
		line, err := lines.ReadBytes('\n')
		n.log.Write(line)
		var event struct{ Msg, Address string }
		if json.Unmarshal(line, &event) == nil {
			switch event.Msg {
			case "API listening":
				addresses = append(addresses, event.Address)
			case "node ready":
				ready <- addresses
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

// Restart stops the node and starts it again on the same data directory.
func (n *Node) Restart() {
	n.t.Helper()
	n.Stop()
	n.start()
}

func (n *Node) kill() {
	if n.exited == nil {
		return
	}
	n.cmd.Process.Kill()
	<-n.exited
}

// URL is the base URL of the API.
func (n *Node) URL() string { return "https://" + n.Address }

// HTTPClient trusts the certificate the node's bootstrap file names now, and
// opens a new connection for every request.
func (n *Node) HTTPClient() *http.Client {
	n.t.Helper()
	certificate, err := os.ReadFile(n.Config.Path("tls.crt"))
	if err != nil {
		n.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		n.t.Fatal("no certificate in tls.crt")
	}
	return &http.Client{
		Timeout:   deadline,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true},
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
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
