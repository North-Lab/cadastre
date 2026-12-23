package harness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// The versions that homelab-redux uses. The Go checksum database makes each one
// stand for one source. The provider's module has no /v3 in its path, so Go knows
// v3.6.2 only by its commit.
const (
	hashicorpDNSVersion = "3.6.2"
	hashicorpDNSModule  = "github.com/hashicorp/terraform-provider-dns@v1.0.1-0.20260911123326-9b95397d92a2"
	externalDNSModule   = "sigs.k8s.io/external-dns@v0.24.0"
)

var hashicorpDNSHome = sync.OnceValues(func() (string, error) {
	home := filepath.Join(filepath.Dir(binaryPath), "hashicorp-home")
	return home, buildReleased(hashicorpDNSModule, filepath.Join(home, pluginDir("hashicorp", "dns", hashicorpDNSVersion)))
})

var externalDNSPath = sync.OnceValues(func() (string, error) {
	dir := filepath.Dir(binaryPath)
	return filepath.Join(dir, "external-dns"), buildReleased(externalDNSModule, dir)
})

// buildReleased puts the program of a released module in the directory, built
// with the dependencies that the release chose and not with ours.
func buildReleased(module, dir string) error {
	build := exec.Command("go", "install", module)
	build.Env = append(os.Environ(), "GOBIN="+dir)
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("building %s: %w\n%s", module, err, out)
	}
	return nil
}
