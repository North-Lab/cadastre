package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestInvalidBootstrapFileStopsTheStartNamingTheSetting(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-hunter2"
	set := func(name string, value any) func(*testing.T, *harness.Config) {
		return func(_ *testing.T, c *harness.Config) { c.Set(name, value) }
	}
	unset := func(name string) func(*testing.T, *harness.Config) {
		return func(_ *testing.T, c *harness.Config) { c.Unset(name) }
	}
	write := func(name, content string) func(*testing.T, *harness.Config) {
		return func(t *testing.T, c *harness.Config) { c.WriteFile(t, name, content) }
	}
	remove := func(name string) func(*testing.T, *harness.Config) {
		return func(t *testing.T, c *harness.Config) {
			if err := os.Remove(c.Path(name)); err != nil {
				t.Fatal(err)
			}
		}
	}

	otherKey := func(t *testing.T, c *harness.Config) {
		certificate, err := os.ReadFile(c.Path("tls.crt"))
		if err != nil {
			t.Fatal(err)
		}
		c.WriteCertificate(t, "other.test")
		c.WriteFile(t, "tls.crt", string(certificate))
	}

	for name, test := range map[string]struct {
		change  func(*testing.T, *harness.Config)
		setting string
		reason  string
	}{
		"unknown setting":             {set("api.lisen", "127.0.0.1:0"), "api.lisen", "unknown setting"},
		"unknown table":               {set("web.listen", "127.0.0.1:0"), "web.listen", "unknown setting"},
		"wrong type":                  {set("api.listen", "127.0.0.1:0"), "api.listen", "incompatible types"},
		"no data directory":           {unset("data_dir"), "data_dir", "required"},
		"relative data directory":     {set("data_dir", "data"), "data_dir", "not an absolute path"},
		"data directory is a file":    {func(_ *testing.T, c *harness.Config) { c.Set("data_dir", c.Path("tls.crt")) }, "data_dir", "not a directory"},
		"no node ID":                  {unset("node.id"), "node.id", "required"},
		"invalid node ID":             {set("node.id", "dns 1"), "node.id", "must be 1 to 63"},
		"no listen address":           {unset("api.listen"), "api.listen", "required"},
		"listen address with a name":  {set("api.listen", []string{"localhost:0"}), "api.listen", "is not an IP address and port"},
		"listen address without port": {set("api.listen", []string{"127.0.0.1"}), "api.listen", "is not an IP address and port"},
		"listen address not local":    {set("api.listen", []string{"192.0.2.1:0"}), "api.listen", "cannot assign requested address"},
		"no DNS address":              {unset("dns.listen"), "dns.listen", "required"},
		"DNS address with a name":     {set("dns.listen", []string{"localhost:53"}), "dns.listen", "is not an IP address and port"},
		"DNS address not local":       {set("dns.listen", []string{"192.0.2.1:0"}), "dns.listen", "cannot assign requested address"},
		"metrics without an address":  {set("metrics.listen", []string{}), "metrics.listen", "required"},
		"metrics address with a name": {set("metrics.listen", []string{"localhost:9153"}), "metrics.listen", "is not an IP address and port"},
		"metrics address not local":   {set("metrics.listen", []string{"192.0.2.1:0"}), "metrics.listen", "cannot assign requested address"},
		"cluster address with a name": {set("cluster.address", "localhost:8444"), "cluster.address", "is not the IP address and port"},
		"cluster address for all":     {set("cluster.address", "0.0.0.0:8444"), "cluster.address", "is not the IP address and port"},
		"cluster address on a link":   {set("cluster.address", "[fe80::1%eth0]:8444"), "cluster.address", "is not the IP address and port"},
		"virtual IP interface name":   {set("virtual_ip.interface", "eth0/1"), "virtual_ip.interface", "is not the name of a network interface"},
		"no snapshot directory":       {set("snapshots", map[string]any{}), "snapshots.directory", "required"},
		"relative snapshot directory": {set("snapshots.directory", "snapshots"), "snapshots.directory", "not an absolute path"},
		"snapshots in data_dir":       {func(_ *testing.T, c *harness.Config) { c.Set("snapshots.directory", c.Path("data/snapshots")) }, "snapshots.directory", "must not be in data_dir"},
		"no certificate setting":      {unset("api.certificate_file"), "api.certificate_file", "required"},
		"no certificate file":         {remove("tls.crt"), "api.certificate_file", "no such file"},
		"damaged certificate":         {write("tls.crt", secret), "api.certificate_file", "certificate input"},
		"no private key setting":      {unset("api.private_key_file"), "api.private_key_file", "required"},
		"no private key file":         {remove("tls.key"), "api.private_key_file", "no such file"},
		"damaged private key":         {write("tls.key", secret), "api.private_key_file", "key input"},
		"another certificate's key":   {otherKey, "api.private_key_file", "does not match"},
		"no encryption key setting":   {unset("encryption_key_file"), "encryption_key_file", "required"},
		"no encryption key file":      {remove("encryption.key"), "encryption_key_file", "no such file"},
		"empty encryption key":        {write("encryption.key", ""), "encryption_key_file", "must hold 32 random bytes"},
		"encryption key not base64":   {write("encryption.key", secret), "encryption_key_file", "must hold 32 random bytes"},
		"encryption key too short":    {write("encryption.key", "aHVudGVyMi1odW50ZXIy"), "encryption_key_file", "must hold 32 random bytes"},
		"no admin hash setting":       {unset("emergency_admin.password_hash_file"), "emergency_admin.password_hash_file", "required"},
		"no admin hash file":          {remove("admin.hash"), "emergency_admin.password_hash_file", "no such file"},
		"password instead of a hash":  {write("admin.hash", secret), "emergency_admin.password_hash_file", "not a bcrypt hash"},
		"weak admin hash":             {write("admin.hash", "$2a$04$zVHmKQtGGQob.b/Nc7l9NO8UlrYcW05FiuCj/SxsFO/ZtiN9.mNzy"), "emergency_admin.password_hash_file", "cost is 4"},
		"truncated admin hash":        {write("admin.hash", "$2a$12$zVHmKQtGGQob.b/Nc7l9NO8UlrYcW05FiuCj/SxsFO/ZtiN9.mNz"), "emergency_admin.password_hash_file", "not a bcrypt hash"},
		"secret instead of its file":  {set("encryption_key_file", secret), "encryption_key_file", "not an absolute path"},
		"secret that looks absolute":  {set("encryption_key_file", "/"+secret), "encryption_key_file", "no such file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := harness.NewConfig(t)
			test.change(t, config)
			before := listFiles(t, config.Dir)

			result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
			if result.Code != 1 {
				t.Errorf("exit code %d, want 1", result.Code)
			}
			if !strings.Contains(result.Stderr, test.setting) || !strings.Contains(result.Stderr, test.reason) {
				t.Errorf("the message does not say %q about %s:\n%s", test.reason, test.setting, result.Stderr)
			}
			if output := result.Stdout + result.Stderr; strings.Contains(output, secret) || strings.Contains(output, "aHVudGVy") {
				t.Errorf("the output shows the content of a secret file:\n%s", output)
			}
			for file := range listFiles(t, config.Dir) {
				if !before[file] && file != "bootstrap.toml" {
					t.Errorf("the start created %s", file)
				}
			}
		})
	}
}

func listFiles(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			relative, _ := filepath.Rel(dir, path)
			files[relative] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestEveryInvalidSettingIsNamedAtOnce(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.Unset("node.id")
	config.WriteFile(t, "tls.key", "damaged")
	config.Unset("encryption_key_file")
	result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
	for _, setting := range []string{"node.id", "api.private_key_file", "encryption_key_file"} {
		if !strings.Contains(result.Stderr, setting) {
			t.Errorf("the message does not name %s:\n%s", setting, result.Stderr)
		}
	}
}

func TestMissingBootstrapFileIsNamed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "absent.toml")
	result := harness.Run(t, "", "serve", "-bootstrap", path)
	if result.Code != 1 || !strings.Contains(result.Stderr, path) {
		t.Fatalf("exit code %d, stderr:\n%s", result.Code, result.Stderr)
	}
}

func TestDataDirectoryKeepsItsNodeID(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	harness.Start(t, config).Stop()

	config.Set("node.id", "node-2")
	result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
	if result.Code != 1 || !strings.Contains(result.Stderr, "node.id") || !strings.Contains(result.Stderr, "node-1") {
		t.Fatalf("exit code %d, stderr:\n%s", result.Code, result.Stderr)
	}
}

func TestDataDirectoryServesOneProcess(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	harness.Start(t, config)
	result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
	if result.Code != 1 || !strings.Contains(result.Stderr, "data_dir") || !strings.Contains(result.Stderr, "in use") {
		t.Fatalf("exit code %d, stderr:\n%s", result.Code, result.Stderr)
	}
}

func TestFailedFirstStartDoesNotFixTheNodeID(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.Set("api.listen", []string{"192.0.2.1:0"})
	if result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t)); result.Code != 1 {
		t.Fatalf("exit code %d, stderr:\n%s", result.Code, result.Stderr)
	}

	config.Set("api.listen", []string{"127.0.0.1:0"})
	config.Set("node.id", "node-2")
	harness.Start(t, config)
}
