package harness

import (
	"os/exec"
	"testing"
	"time"
)

const externalDNSDeadline = 2 * time.Minute

// ExternalDNS is the released external-dns, which keeps a node's records in step
// with the routes of a Kubernetes API.
type ExternalDNS struct {
	t    testing.TB
	path string
	env  []string
	args []string
}

func NewExternalDNS(t testing.TB, node *Node, kubernetes *Kubernetes, keyName, secret string, settings ...string) *ExternalDNS {
	t.Helper()
	path, err := externalDNSPath()
	if err != nil {
		t.Fatal(err)
	}
	host, port := node.dnsHostAndPort()
	return &ExternalDNS{t: t, path: path,
		env: []string{
			"HOME=" + t.TempDir(),
			"EXTERNAL_DNS_RFC2136_TSIG_KEYNAME=" + keyName,
			"EXTERNAL_DNS_RFC2136_TSIG_SECRET=" + secret,
			"EXTERNAL_DNS_RFC2136_TSIG_SECRET_ALG=hmac-sha256",
		},
		args: append([]string{
			"--once", "--server=" + kubernetes.URL, "--metrics-address=127.0.0.1:0",
			"--provider=rfc2136", "--rfc2136-host=" + host, "--rfc2136-port=" + port,
		}, settings...),
	}
}

// Sync runs external-dns until it has compared and changed the records once.
func (e *ExternalDNS) Sync() Result {
	e.t.Helper()
	return run(e.t, externalDNSDeadline, func(cmd *exec.Cmd) { cmd.Env = e.env }, e.path, e.args...)
}

// MustSync returns the log of the run.
func (e *ExternalDNS) MustSync() string {
	e.t.Helper()
	result := e.Sync()
	if result.Code != 0 {
		e.t.Fatalf("external-dns exited with %d\n%s", result.Code, result.Stderr)
	}
	return result.Stderr
}
