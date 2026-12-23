package harness

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
)

// NeedsRoot skips a test that needs root and ip where it has neither. The checks set
// CADASTRE_TEST_AS_ROOT, so that there it fails instead of being left out unseen.
func NeedsRoot(t testing.TB) {
	t.Helper()
	_, err := exec.LookPath("ip")
	if os.Geteuid() == 0 && err == nil {
		return
	}
	if os.Getenv("CADASTRE_TEST_AS_ROOT") != "" {
		t.Fatal("the test needs root and the command ip, from iproute2")
	}
	t.Skip("the test needs root and the command ip, from iproute2")
}

var lastNetwork atomic.Uint32

// Network connects nodes that each have a network namespace. Clients and nodes use two
// separate bridges, so a node can be cut off from the others while clients reach it.
type Network struct {
	name   string
	number uint32
	nodes  map[string]string
}

func NewNetwork(t testing.TB) *Network {
	t.Helper()
	NeedsRoot(t)
	n := lastNetwork.Add(1)
	network := &Network{name: fmt.Sprintf("c%x-%d", os.Getpid(), n), number: (uint32(os.Getpid()) + n) % 250, nodes: map[string]string{}}
	for _, bridge := range []string{network.name + "c", network.name + "n"} {
		t.Cleanup(func() { exec.Command("ip", "link", "del", bridge).Run() })
		ip(t, "link", "add", bridge, "type", "bridge")
		ip(t, "link", "set", bridge, "up")
	}
	ip(t, "addr", "add", network.clientAddress(254)+"/24", "dev", network.name+"c")
	return network
}

func (n *Network) clientAddress(host int) string { return fmt.Sprintf("10.213.%d.%d", n.number, host) }

// NewConfig is for a node in a namespace of its own.
func (n *Network) NewConfig(t testing.TB, id string) *Config {
	t.Helper()
	host := len(n.nodes) + 1
	name := fmt.Sprintf("%s-%d", n.name, host)
	n.nodes[id] = name
	// The node's processes have ended by then, because its cleanup comes later.
	t.Cleanup(func() { exec.Command("ip", "netns", "del", name).Run() })
	ip(t, "netns", "add", name)
	inside := func(args ...string) { ip(t, append([]string{"-n", name}, args...)...) }
	inside("link", "set", "lo", "up")
	clients, cluster := n.clientAddress(host), fmt.Sprintf("198.18.%d.%d", n.number, host)
	for suffix, address := range map[string]string{"c": clients, "n": cluster} {
		ip(t, "link", "add", name+suffix, "type", "veth", "peer", "name", "to-"+suffix, "netns", name)
		ip(t, "link", "set", name+suffix, "master", n.name+suffix, "up")
		inside("addr", "add", address+"/24", "dev", "to-"+suffix)
		inside("link", "set", "to-"+suffix, "up")
	}
	config := NewConfig(t)
	config.Set("node.id", id)
	config.Set("api.listen", []string{clients + ":0"})
	config.Set("dns.listen", []string{clients + ":0"})
	config.Set("cluster.address", cluster+":0")
	config.Prefix = []string{"ip", "netns", "exec", name}
	return config
}

// CutOff drops everything between a node and the others, as a broken switch does.
func (n *Network) CutOff(t testing.TB, id string) {
	t.Helper()
	ip(t, "link", "set", n.nodes[id]+"n", "nomaster")
}

func (n *Network) Reconnect(t testing.TB, id string) {
	t.Helper()
	ip(t, "link", "set", n.nodes[id]+"n", "master", n.name+"n")
}

func ip(t testing.TB, args ...string) {
	t.Helper()
	if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
		t.Fatalf("ip %q: %v: %s", args, err, out)
	}
}

// SmallDisk gives a node that has not started yet a disk of its own for its data_dir.
func SmallDisk(t testing.TB, config *Config, megabytes int) {
	t.Helper()
	NeedsRoot(t)
	dir := config.Path("data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, fmt.Sprintf("size=%dm", megabytes)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Unmount(dir, syscall.MNT_DETACH) })
}

const filler = "data/filler"

// FillDisk leaves no room at all on the node's small disk.
func (c *Config) FillDisk(t testing.TB) {
	t.Helper()
	c.FillDiskTo(t, 0)
}

// FillDiskTo leaves this many megabytes.
func (c *Config) FillDiskTo(t testing.TB, megabytes int64) {
	t.Helper()
	file, err := os.Create(c.Path(filler))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for size := 1 << 20; size > 0; {
		if _, err := file.Write(make([]byte, size)); err != nil {
			size /= 2
		}
	}
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(end - megabytes<<20); err != nil {
		t.Fatal(err)
	}
}

func (c *Config) EmptyDisk(t testing.TB) {
	t.Helper()
	if err := os.Remove(c.Path(filler)); err != nil {
		t.Fatal(err)
	}
}
