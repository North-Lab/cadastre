package harness

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// StartReference runs NSD, an authoritative server with a BSD licence, on a local
// address that it returns. The zones are zone files by the name of the zone.
func StartReference(t *testing.T, zones map[string]string) string {
	t.Helper()
	nsd, err := exec.LookPath("nsd")
	if err != nil {
		t.Fatalf("this test needs nsd, from the packages in .chainguard/ci.yaml: %v", err)
	}
	for range 5 {
		tcp, udp := listenOnOnePort(t)
		address := tcp.Addr().String()
		// NSD opens the port itself, and something else can take it first.
		tcp.Close()
		udp.Close()
		if startReference(t, nsd, address, zones) {
			return address
		}
	}
	t.Fatal("NSD does not start")
	return ""
}

func startReference(t *testing.T, nsd, address string, zones map[string]string) bool {
	t.Helper()
	dir := t.TempDir()
	host, port, _ := strings.Cut(address, ":")
	var config strings.Builder
	fmt.Fprintf(&config, `server:
  ip-address: %s@%s
  username: ""
  chroot: ""
  zonesdir: %q
  zonelistfile: %q
  xfrdir: %q
  pidfile: ""
  xfrdfile: ""
  server-count: 1
  minimal-responses: yes
  refuse-any: no
  rrl-ratelimit: 0
remote-control:
  control-enable: no
`, host, port, dir, filepath.Join(dir, "zone.list"), dir)
	for name, content := range zones {
		if err := os.WriteFile(filepath.Join(dir, name+".zone"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&config, "zone:\n  name: %q\n  zonefile: %q\n", name, name+".zone")
	}
	path := filepath.Join(dir, "nsd.conf")
	if err := os.WriteFile(path, []byte(config.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	process := exec.CommandContext(ctx, nsd, "-d", "-c", path)
	// It forks, and ends its children only if it is asked to end.
	process.Cancel = func() error { return process.Process.Signal(os.Interrupt) }
	process.WaitDelay = exitDeadline
	var log LogBuffer
	process.Stdout, process.Stderr = &log, &log
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { process.Wait(); close(exited) }()
	t.Cleanup(func() {
		stop()
		<-exited
		if t.Failed() {
			t.Logf("log of NSD:\n%s", log.String())
		}
	})
	for start := time.Now(); time.Since(start) < deadline; {
		if answers(address) == nil {
			return true
		}
		select {
		case <-exited:
			t.Logf("NSD ended: %s", log.String())
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("NSD does not answer")
	return false
}

// answers fails unless a DNS server answers at the address.
func answers(address string) error {
	m := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET}}}
	packet, err := m.Pack()
	if err != nil {
		return err
	}
	response, err := askOverTCP(address, packet)
	if err == nil && len(response) < 12 {
		err = errors.New("the answer is too short")
	}
	return err
}

// framed puts the length in front of a message, as DNS over TCP does.
func framed(packet []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
}

func askOverTCP(address string, packet []byte) ([]byte, error) {
	connection, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(time.Second))
	if _, err := connection.Write(framed(packet)); err != nil {
		return nil, err
	}
	var length [2]byte
	if _, err := io.ReadFull(connection, length[:]); err != nil {
		return nil, err
	}
	response := make([]byte, binary.BigEndian.Uint16(length[:]))
	_, err = io.ReadFull(connection, response)
	return response, err
}
