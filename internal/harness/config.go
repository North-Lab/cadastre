package harness

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"golang.org/x/crypto/bcrypt"
)

const (
	AdminUser     = "admin"
	AdminPassword = "correct horse battery staple"
)

// Config is a Bootstrap file and the files it points to, valid until a test
// changes it.
type Config struct {
	Dir string
	// Env is added to the environment of the node.
	Env []string
	// Prefix comes before the binary in the command line of the node.
	Prefix []string
	// ServeFlags are added to the command that runs the node.
	ServeFlags []string
	settings   map[string]any
	// binary replaces the one that Main built, if it is not empty.
	binary string
	// namespace is the network namespace of the node, if it has one of its own.
	namespace string
	// start starts the node's process in another way than usual, if it is not nil.
	start func(*exec.Cmd) error
	// dial reaches the node from beside it. It is nil without a namespace.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
}

func NewConfig(t testing.TB) *Config {
	t.Helper()
	c := &Config{Dir: t.TempDir(), settings: map[string]any{}}

	hash, err := bcrypt.GenerateFromPassword([]byte(AdminPassword), 10)
	if err != nil {
		t.Fatal(err)
	}
	c.WriteFile(t, "admin.hash", string(hash)+"\n")
	c.WriteFile(t, "encryption.key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))+"\n")
	c.WriteCertificate(t, "cadastre.test")

	c.Set("data_dir", c.Path("data"))
	c.Set("encryption_key_file", c.Path("encryption.key"))
	c.Set("node.id", "node-1")
	c.Set("api.listen", []string{"127.0.0.1:0"})
	c.Set("dns.listen", []string{"127.0.0.1:0"})
	c.Set("metrics.listen", []string{"127.0.0.1:0"})
	c.Set("api.certificate_file", c.Path("tls.crt"))
	c.Set("api.private_key_file", c.Path("tls.key"))
	c.Set("emergency_admin.password_hash_file", c.Path("admin.hash"))
	return c
}

func (c *Config) Path(name string) string { return filepath.Join(c.Dir, name) }

func (c *Config) WriteFile(t testing.TB, name, content string) {
	t.Helper()
	if err := os.WriteFile(c.Path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Set gives a setting a value. A dot in the name separates a table from its key.
func (c *Config) Set(name string, value any) {
	table, key := c.locate(name)
	table[key] = value
}

func (c *Config) Get(name string) any {
	table, key := c.locate(name)
	return table[key]
}

func (c *Config) Unset(name string) {
	table, key := c.locate(name)
	delete(table, key)
}

func (c *Config) locate(name string) (map[string]any, string) {
	section, key, nested := strings.Cut(name, ".")
	if !nested {
		return c.settings, name
	}
	table, ok := c.settings[section].(map[string]any)
	if !ok {
		table = map[string]any{}
		c.settings[section] = table
	}
	return table, key
}

func (c *Config) Write(t testing.TB) string {
	t.Helper()
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(c.settings); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(t, "bootstrap.toml", b.String())
	return c.Path("bootstrap.toml")
}

// WriteCertificate replaces the node's certificate and key with a new
// self-signed pair for 127.0.0.1.
func (c *Config) WriteCertificate(t testing.TB, commonName string) {
	t.Helper()
	pair := newCertificate(t, commonName)
	c.WriteFile(t, "tls.crt", pair.certificate)
	c.WriteFile(t, "tls.key", pair.key)
}

// Trust makes the certificates of these upstreams the only ones that the node
// trusts, as if they were the system's.
func (c *Config) Trust(t testing.TB, upstreams ...*SecureUpstream) {
	t.Helper()
	var all strings.Builder
	for _, u := range upstreams {
		all.WriteString(u.certificate)
	}
	c.WriteFile(t, "trusted.crt", all.String())
	c.Env = []string{"SSL_CERT_FILE=" + c.Path("trusted.crt"), "SSL_CERT_DIR=" + c.Path("none")}
}

type keyPair struct{ certificate, key string }

// newCertificate makes a self-signed certificate for 127.0.0.1 and dnsNames.
func newCertificate(t testing.TB, commonName string, dnsNames ...string) keyPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		DNSNames:              dnsNames,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})),
	}
}
