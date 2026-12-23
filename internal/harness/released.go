package harness

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// hashicorpDNSVersion is the release whose commit released/go.mod names.
const hashicorpDNSVersion = "3.6.2"

var hashicorpDNSHome = sync.OnceValues(func() (string, error) {
	home := filepath.Join(filepath.Dir(binaryPath), "hashicorp-home")
	target := filepath.Join(home, pluginDir("hashicorp", "dns", hashicorpDNSVersion), "terraform-provider-dns")
	return home, buildReleased("github.com/hashicorp/terraform-provider-dns", target)
})

var externalDNSPath = sync.OnceValues(func() (string, error) {
	target := filepath.Join(filepath.Dir(binaryPath), "external-dns")
	return target, buildReleased("sigs.k8s.io/external-dns", target)
})

// buildReleased builds a tool of the module in released. The two tools share its
// dependencies, so the provider gets a few in newer versions than its release has.
func buildReleased(program, target string) error {
	root, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	if err != nil {
		return fmt.Errorf("finding the module's directory: %w", err)
	}
	module := filepath.Join(strings.TrimSpace(string(root)), "internal", "harness", "released")
	if out, err := exec.Command("go", "build", "-C", module, "-buildvcs=false", "-o", target, program).CombinedOutput(); err != nil {
		return fmt.Errorf("building %s: %w\n%s", program, err, out)
	}
	return nil
}
