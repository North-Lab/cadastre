package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	tofuDeadline    = 2 * time.Minute
	providerPackage = "github.com/North-Lab/cadastre/cmd/terraform-provider-cadastre"
)

// pluginDir is where OpenTofu looks for a local provider, relative to the home
// directory. docs/operating.md tells people to install ours there.
func pluginDir(namespace, name, version string) string {
	return filepath.Join(".terraform.d", "plugins", "registry.opentofu.org", namespace, name, version, runtime.GOOS+"_"+runtime.GOARCH)
}

// cadastreHome is a home directory with only Cadastre's provider installed in it.
var cadastreHome = sync.OnceValues(func() (string, error) {
	home := filepath.Join(filepath.Dir(binaryPath), "home")
	target := filepath.Join(home, pluginDir("north-lab", "cadastre", "0.1.0"), "terraform-provider-cadastre")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", target, providerPackage).CombinedOutput(); err != nil {
		return "", errors.New("building Cadastre's provider: " + err.Error() + "\n" + string(out))
	}
	return home, nil
})

// Tofu is a directory with an OpenTofu configuration for one node.
type Tofu struct {
	Dir string

	t   testing.TB
	env []string
}

const cadastreSettings = `terraform {
  required_providers {
    cadastre = {
      source = "north-lab/cadastre"
    }
  }
}
`

const hashicorpDNSSettings = `terraform {
  required_providers {
    dns = {
      source  = "hashicorp/dns"
      version = "` + hashicorpDNSVersion + `"
    }
  }
}

provider "dns" {
  update {}
}
`

// NewTofu prepares a directory whose configuration reaches the node as the
// emergency admin.
func NewTofu(t testing.TB, node *Node) *Tofu {
	t.Helper()
	home, err := cadastreHome()
	if err != nil {
		t.Fatal(err)
	}
	return newTofu(t, home, cadastreSettings,
		"CADASTRE_URL="+node.URL(),
		"CADASTRE_PASSWORD="+AdminPassword,
		"CADASTRE_CA_CERTIFICATE_FILE="+node.Config.Path("tls.crt"),
	)
}

// NewHashicorpDNSTofu prepares a directory for the released hashicorp/dns
// provider, which sends the node updates signed with the key.
func NewHashicorpDNSTofu(t testing.TB, node *Node, keyName, secret string) *Tofu {
	t.Helper()
	home, err := hashicorpDNSHome()
	if err != nil {
		t.Fatal(err)
	}
	w := newTofu(t, home, hashicorpDNSSettings,
		"DNS_UPDATE_KEYNAME="+keyName+".",
		"DNS_UPDATE_KEYALGORITHM=hmac-sha256",
		"DNS_UPDATE_KEYSECRET="+secret,
	)
	w.SendUpdatesTo(node)
	return w
}

// SendUpdatesTo changes the server of the hashicorp/dns provider.
func (w *Tofu) SendUpdatesTo(node *Node) {
	host, port := node.dnsHostAndPort()
	w.Setenv("DNS_UPDATE_SERVER", host)
	w.Setenv("DNS_UPDATE_PORT", port)
}

// newTofu prepares a directory for the providers in the home directory. Any
// request to a provider registry fails.
func newTofu(t testing.TB, home, settings string, env ...string) *Tofu {
	t.Helper()
	const nothingListens = "http://127.0.0.1:1"
	w := &Tofu{Dir: t.TempDir(), t: t, env: append([]string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + os.TempDir(),
		"HTTPS_PROXY=" + nothingListens,
		"HTTP_PROXY=" + nothingListens,
		"TF_IN_AUTOMATION=1",
	}, env...)}
	w.WriteFile("providers.tf", settings)
	w.MustRun("init")
	return w
}

// Setenv replaces a variable of the commands that follow. An empty value unsets it.
func (w *Tofu) Setenv(name, value string) {
	w.env = slices.DeleteFunc(w.env, func(v string) bool { return strings.HasPrefix(v, name+"=") })
	if value != "" {
		w.env = append(w.env, name+"="+value)
	}
}

func (w *Tofu) WriteFile(name, content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.Dir, name), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// Write replaces main.tf.
func (w *Tofu) Write(config string) {
	w.t.Helper()
	w.WriteFile("main.tf", config)
}

func (w *Tofu) Run(args ...string) Result {
	w.t.Helper()
	return run(w.t, tofuDeadline, func(cmd *exec.Cmd) { cmd.Dir, cmd.Env = w.Dir, w.env }, "tofu", args...)
}

func (w *Tofu) MustRun(args ...string) string {
	w.t.Helper()
	result := w.Run(args...)
	if result.Code != 0 {
		w.t.Fatalf("tofu %s exited with %d\n%s%s", strings.Join(args, " "), result.Code, result.Stdout, result.Stderr)
	}
	return result.Stdout
}

// Apply applies main.tf and fails the test unless a second plan is empty.
func (w *Tofu) Apply(args ...string) {
	w.t.Helper()
	w.MustRun(append([]string{"apply", "-auto-approve", "-input=false", "-no-color"}, args...)...)
	w.RequireEmptyPlan()
}

func (w *Tofu) RequireEmptyPlan() {
	w.t.Helper()
	result := w.Run("plan", "-detailed-exitcode", "-input=false", "-no-color")
	if result.Code != 0 {
		w.t.Fatalf("the plan is not empty (exit code %d)\n%s%s", result.Code, result.Stdout, result.Stderr)
	}
}

// Plan returns what a plan would do to each resource that it changes, such as
// "create", "update" or "delete create".
func (w *Tofu) Plan() map[string]string {
	w.t.Helper()
	w.MustRun("plan", "-input=false", "-no-color", "-out=saved.plan")
	var plan struct {
		ResourceChanges []struct {
			Address string
			Change  struct{ Actions []string }
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal([]byte(w.MustRun("show", "-json", "saved.plan")), &plan); err != nil {
		w.t.Fatal(err)
	}
	changes := map[string]string{}
	for _, c := range plan.ResourceChanges {
		if actions := strings.Join(c.Change.Actions, " "); actions != "no-op" && actions != "read" {
			changes[c.Address] = actions
		}
	}
	return changes
}

// Diagnostic is an error as OpenTofu shows it.
type Diagnostic struct {
	Severity string
	Summary  string
	Detail   string
	// Address is the resource at fault.
	Address string
	// Snippet is the configuration that the error points at.
	Snippet struct{ Code string }
}

// Refused runs a command that must fail, and returns its errors.
func (w *Tofu) Refused(args ...string) []Diagnostic {
	w.t.Helper()
	result := w.Run(append(args, "-json")...)
	if result.Code == 0 {
		w.t.Fatalf("tofu %s succeeded\n%s", strings.Join(args, " "), result.Stdout)
	}
	var errs []Diagnostic
	for line := range strings.Lines(result.Stdout) {
		var event struct{ Diagnostic Diagnostic }
		if json.Unmarshal([]byte(line), &event) == nil && event.Diagnostic.Severity == "error" {
			errs = append(errs, event.Diagnostic)
		}
	}
	if len(errs) == 0 {
		w.t.Fatalf("tofu %s failed without an error to read\n%s%s", strings.Join(args, " "), result.Stdout, result.Stderr)
	}
	return errs
}
