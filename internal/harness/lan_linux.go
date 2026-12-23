package harness

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var lastLAN atomic.Uint32

// LAN is an Ethernet segment with a client on it. Each node that joins it has a
// network namespace of its own, so it needs root, and the commands ip and nft.
type LAN struct {
	t      testing.TB
	name   string
	client string
	ports  map[*Config]string
}

// NewLAN has the client at 10.77.0.100 and fd77::100.
func NewLAN(t testing.TB) *LAN {
	t.Helper()
	NeedsRoot(t)
	l := &LAN{t: t, name: fmt.Sprintf("cad%d-%d", os.Getpid(), lastLAN.Add(1)), ports: map[*Config]string{}}
	l.client = l.addNamespace("client")
	l.run("-n", l.client, "link", "add", "bridge", "type", "bridge", "mcast_snooping", "0")
	l.addAddresses(l.client, "bridge", 100)
	return l
}

func (l *LAN) addNamespace(name string) string {
	l.t.Helper()
	namespace := l.name + "-" + name
	l.run("netns", "add", namespace)
	l.t.Cleanup(func() { exec.Command("ip", "netns", "delete", namespace).Run() })
	l.run("-n", namespace, "link", "set", "lo", "up")
	return namespace
}

func (l *LAN) addAddresses(namespace, device string, host int) {
	l.t.Helper()
	l.run("-n", namespace, "link", "set", device, "up")
	l.run("-n", namespace, "address", "add", fmt.Sprintf("10.77.0.%d/24", host), "dev", device)
	l.run("-n", namespace, "address", "add", fmt.Sprintf("fd77::%d/64", host), "dev", device, "nodad")
}

// NewConfig is for the node node-1, node-2 and so on, whose addresses are 10.77.0.1,
// fd77::1 and so on. Its interface is lan0.
func (l *LAN) NewConfig(number int) *Config {
	l.t.Helper()
	config := NewConfig(l.t)
	id := fmt.Sprintf("node-%d", number)
	config.namespace = l.addNamespace(id)
	config.Prefix = []string{"ip", "netns", "exec", config.namespace}
	config.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialIn(ctx, config.namespace, network, address)
	}
	port := fmt.Sprintf("port%d", number)
	l.ports[config] = port
	l.run("-n", l.client, "link", "add", port, "type", "veth", "peer", "name", "lan0", "netns", config.namespace)
	l.run("-n", l.client, "link", "set", port, "master", "bridge", "up")
	l.addAddresses(config.namespace, "lan0", number)
	config.Set("node.id", id)
	config.Set("cluster.address", fmt.Sprintf("10.77.0.%d:8444", number))
	config.Set("dns.listen", []string{"0.0.0.0:53"})
	config.Set("virtual_ip.interface", "lan0")
	return config
}

// DropCapabilities starts the node without these, such as unix.CAP_NET_RAW.
func (c *Config) DropCapabilities(capabilities ...uintptr) {
	c.start = func(cmd *exec.Cmd) error {
		result := make(chan error, 1)
		go func() {
			// A process inherits the limits of the thread that starts it. This one ends with the goroutine.
			runtime.LockOSThread()
			for _, capability := range capabilities {
				if err := unix.Prctl(unix.PR_CAPBSET_DROP, capability, 0, 0, 0); err != nil {
					result <- err
					return
				}
			}
			result <- cmd.Start()
		}()
		return <-result
	}
}

// Freeze keeps the node from doing anything, until it is killed or thawed. The signal
// alone is not enough, because the node can still answer before it takes effect.
func (n *Node) Freeze() {
	n.t.Helper()
	n.cmd.Process.Signal(syscall.SIGSTOP)
	for start := time.Now(); !n.isFrozen(); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			n.t.Fatal("the node still runs 5 seconds after SIGSTOP")
		}
	}
}

func (n *Node) isFrozen() bool {
	threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", n.PID()))
	if err != nil || len(threads) == 0 {
		return false
	}
	for _, thread := range threads {
		stat, err := os.ReadFile(thread)
		// The state follows the name, which is in parentheses.
		if err != nil || !bytes.HasPrefix(stat[bytes.LastIndexByte(stat, ')')+1:], []byte(" T")) {
			return false
		}
	}
	return true
}

func (n *Node) Thaw() { n.cmd.Process.Signal(syscall.SIGCONT) }

// CutOff takes the node from the segment, without a sign of that on its interface.
func (l *LAN) CutOff(config *Config) {
	l.t.Helper()
	l.run("-n", l.client, "link", "set", l.ports[config], "nomaster")
}

func (l *LAN) Reconnect(config *Config) {
	l.t.Helper()
	l.run("-n", l.client, "link", "set", l.ports[config], "master", "bridge")
}

// Dial connects from the client.
func (l *LAN) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return dialIn(ctx, l.client, network, address)
}

// ListenPacket opens a socket of the client, such as one for "ip4:112".
func (l *LAN) ListenPacket(network, address string) net.PacketConn {
	l.t.Helper()
	var connection net.PacketConn
	err := inNamespace(l.client, func() (err error) {
		connection, err = net.ListenPacket(network, address)
		return err
	})
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { connection.Close() })
	return connection
}

// RunAt runs a command beside the node.
func (l *LAN) RunAt(config *Config, name string, args ...string) string {
	l.t.Helper()
	return l.run(append([]string{"netns", "exec", config.namespace, name}, args...)...)
}

func (l *LAN) run(args ...string) string {
	l.t.Helper()
	out, err := exec.Command("ip", args...).CombinedOutput()
	if err != nil {
		l.t.Fatalf("ip %s: %v; these tests need root, iproute2 and nftables\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func dialIn(ctx context.Context, namespace, network, address string) (net.Conn, error) {
	var connection net.Conn
	err := inNamespace(namespace, func() (err error) {
		connection, err = (&net.Dialer{}).DialContext(ctx, network, address)
		return err
	})
	return connection, err
}

// inNamespace leaves the thread locked if it cannot go back, which ends the thread.
func inNamespace(namespace string, do func() error) error {
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		result <- func() error {
			home, err := os.Open("/proc/thread-self/ns/net")
			if err != nil {
				return err
			}
			defer home.Close()
			other, err := os.Open("/run/netns/" + namespace)
			if err != nil {
				return err
			}
			defer other.Close()
			if err := unix.Setns(int(other.Fd()), unix.CLONE_NEWNET); err != nil {
				return err
			}
			defer func() {
				if unix.Setns(int(home.Fd()), unix.CLONE_NEWNET) == nil {
					runtime.UnlockOSThread()
				}
			}()
			return do()
		}()
	}()
	return <-result
}
