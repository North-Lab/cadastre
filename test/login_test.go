package test

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/harness"
)

// commandLine runs the command as one person on one computer.
type commandLine struct {
	t      *testing.T
	home   string
	dir    string
	env    []string
	issuer *harness.IdentityProvider
}

func newCommandLine(t *testing.T, node *harness.Node, provider *harness.IdentityProvider) *commandLine {
	t.Helper()
	home := t.TempDir()
	return &commandLine{t: t, home: home, issuer: provider, env: append(provider.Trust(),
		"HOME="+home, "CADASTRE_URL="+node.URL(), "CADASTRE_CA_CERTIFICATE_FILE="+node.Config.Path("tls.crt"))}
}

func (c *commandLine) command(args ...string) (*exec.Cmd, *strings.Builder) {
	command := harness.Command(args...)
	command.Env, command.Dir = c.env, c.dir
	var stderr strings.Builder
	command.Stderr = &stderr
	return command, &stderr
}

func (c *commandLine) run(args ...string) harness.Result {
	c.t.Helper()
	command, stderr := c.command(args...)
	stdout, err := command.Output()
	if _, failed := err.(*exec.ExitError); err != nil && !failed {
		c.t.Fatal(err)
	}
	return harness.Result{Code: command.ProcessState.ExitCode(), Stdout: string(stdout), Stderr: stderr.String()}
}

var shownCode = regexp.MustCompile(`code (\S+)`)

// login runs the login, and calls decide with the code that it shows.
func (c *commandLine) login(decide func(code string), flags ...string) harness.Result {
	c.t.Helper()
	command, stderr := c.command(append([]string{"login"}, flags...)...)
	output, err := command.StdoutPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		c.t.Fatal(err)
	}
	var stdout strings.Builder
	for lines := bufio.NewScanner(output); lines.Scan(); {
		stdout.WriteString(lines.Text() + "\n")
		if code := shownCode.FindStringSubmatch(lines.Text()); code != nil {
			if !strings.Contains(stdout.String(), c.issuer.URL+"/activate") {
				c.t.Errorf("no address is shown before the code: %q", stdout.String())
			}
			decide(code[1])
		}
	}
	command.Wait()
	return harness.Result{Code: command.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}
}

func (c *commandLine) approveAs(claims claims) func(string) {
	return func(code string) { c.issuer.Approve(code, claims) }
}

func (c *commandLine) sessionFile() string {
	return filepath.Join(c.home, ".config", "cadastre", "session.json")
}

func TestCommandLineShowsThatTheQuorumIsLost(t *testing.T) {
	t.Parallel()
	provider := harness.NewIdentityProvider(t)
	var configs []*harness.Config
	for _, id := range []string{"node-1", "node-2"} {
		config := harness.NewClusterConfig(t, id)
		config.Env = provider.Trust()
		configs = append(configs, config)
	}
	nodes := harness.StartClusterOf(t, configs...)
	requireStatus(t, "setting the identity provider", http.StatusCreated, "")(
		nodes[0].AdminClient().CreateIdentityProviderWithResponse(t.Context(), mapping(provider)))
	joe := newCommandLine(t, nodes[0], provider)
	if got := joe.login(joe.approveAs(claims{"sub": "stable-id", "groups": []string{"dns_admins"}})); got.Code != 0 {
		t.Fatalf("the login gave %+v", got)
	}
	nodes[1].Kill()
	harness.Eventually(t, func() error {
		if got := joe.run("status"); got.Code != 0 || !strings.Contains(got.Stdout, "Quorum:   no\n") || !strings.Contains(got.Stdout, "Leader:   none\n") {
			return fmt.Errorf("with one of two nodes, the status is %+v", got)
		}
		return nil
	})
}

func TestSomeoneLogsInUsesTheCommandLineAndLogsOut(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	if got := joe.login(joe.approveAs(claims{"sub": "stable-id", "groups": []string{"dns_admins"}})); got.Code != 0 || !strings.Contains(got.Stdout, "stable-id") || !strings.Contains(got.Stdout, "admin") {
		t.Fatalf("the login gave %+v", got)
	}

	for path, want := range map[string]os.FileMode{joe.sessionFile(): 0o600, filepath.Dir(joe.sessionFile()): 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has the mode %o", path, info.Mode().Perm())
		}
	}
	content, err := os.ReadFile(joe.sessionFile())
	if err != nil {
		t.Fatal(err)
	}
	var saved struct{ Value string }
	if err := json.Unmarshal(content, &saved); err != nil {
		t.Fatal(err)
	}
	if code := statusCodeWith(t, node, saved.Value); code != http.StatusOK {
		t.Errorf("the stored session gets %d", code)
	}

	// The session remembers the node, so nothing else needs to be set.
	joe.env = append(provider.Trust(), "HOME="+joe.home)
	if got := joe.run("status"); got.Code != 0 || !strings.Contains(got.Stdout, "node-1") || !strings.Contains(got.Stdout, "Quorum:   yes\n") || !strings.Contains(got.Stdout, fmt.Sprintf("Format:   %d\n", formats.Newest)) || !strings.Contains(got.Stdout, "stable-id") || strings.Contains(got.Stdout, saved.Value) {
		t.Errorf("the status is %+v", got)
	}
	if got := joe.run("logout"); got.Code != 0 {
		t.Errorf("the logout gave %+v", got)
	}
	if code := statusCodeWith(t, node, saved.Value); code != http.StatusUnauthorized {
		t.Errorf("after the logout the session gets %d", code)
	}
	if _, err := os.Stat(joe.sessionFile()); !os.IsNotExist(err) {
		t.Errorf("after the logout the file is still there: %v", err)
	}
	for _, command := range []string{"status", "logout"} {
		if got := joe.run(command); got.Code == 0 || !strings.Contains(got.Stderr, "cadastre login") {
			t.Errorf("after the logout, %s gave %+v", command, got)
		}
	}
}

func TestCommandLineShowsWhyAFormatWaits(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	// It listens on another port afterwards, so the login comes later.
	node.Stop()
	node.Config.UseNextVersion(t)
	node.StartAgain()
	joe := newCommandLine(t, node, provider)
	if got := joe.login(joe.approveAs(claims{"sub": "stable-id", "groups": []string{"dns_admins"}})); got.Code != 0 {
		t.Fatalf("the login gave %+v", got)
	}
	harness.Eventually(t, func() error {
		want := fmt.Sprintf("Format:   %d (format %d waits for a snapshot", formats.Newest, formats.Newest+1)
		if got := joe.run("status"); got.Code != 0 || !strings.Contains(got.Stdout, want) || !strings.Contains(got.Stdout, "snapshots.directory") {
			return fmt.Errorf("without a directory for snapshots, the status is %+v", got)
		}
		return nil
	})
}

func TestLoginThatIsNotAllowedStoresNothing(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	for name, test := range map[string]struct {
		decide func(*commandLine) func(string)
		says   string
	}{
		"in no mapped group": {func(c *commandLine) func(string) { return c.approveAs(claims{"groups": []string{"movies"}}) }, `none of your groups has a role in it. They are "movies"`},
		"denied":             {func(c *commandLine) func(string) { return provider.Deny }, "denied"},
		"expired":            {func(c *commandLine) func(string) { return provider.Expire }, "nobody approved the login in time"},
	} {
		someone := newCommandLine(t, node, provider)
		if got := someone.login(test.decide(someone)); got.Code != 1 || !strings.Contains(got.Stderr, test.says) {
			t.Errorf("%s: the login gave %+v", name, got)
		}
		if _, err := os.Stat(someone.sessionFile()); !os.IsNotExist(err) {
			t.Errorf("%s: a session is stored: %v", name, err)
		}
	}
}

func TestLoginStopsWaitingWhenTheCodeRunsOut(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	provider.ExpiresIn = 2
	someone := newCommandLine(t, node, provider)
	if got := someone.login(func(string) {}); got.Code != 1 || !strings.Contains(got.Stderr, "nobody approved the login in time") {
		t.Errorf("the login gave %+v", got)
	}
	if _, err := os.Stat(someone.sessionFile()); !os.IsNotExist(err) {
		t.Errorf("a session is stored: %v", err)
	}
}

func TestLoginWithARelativeCertificatePathWorksFromAnotherDirectory(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	joe.env = append(provider.Trust(), "HOME="+joe.home)
	joe.dir = node.Config.Dir
	if got := joe.login(joe.approveAs(claims{"groups": []string{"family"}}), "-url", node.URL(), "-ca-certificate-file", "tls.crt"); got.Code != 0 {
		t.Fatalf("the login gave %+v", got)
	}
	joe.dir = joe.home
	for _, command := range []string{"status", "logout"} {
		if got := joe.run(command); got.Code != 0 {
			t.Errorf("from another directory, %s gave %+v", command, got)
		}
	}
}

func TestSessionThatEndedOnTheServerIsForgotten(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	if got := joe.login(joe.approveAs(claims{"groups": []string{"family"}})); got.Code != 0 {
		t.Fatalf("the login gave %+v", got)
	}
	if response, err := node.AdminClient().DeleteIdentityProviderWithResponse(t.Context()); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("deleting the identity provider answered %v, %v", response, err)
	}
	if got := joe.run("status"); got.Code != 1 || !strings.Contains(got.Stderr, "cadastre login") {
		t.Errorf("the status is %+v", got)
	}
	if got := joe.run("logout"); got.Code != 0 {
		t.Errorf("the logout gave %+v", got)
	}
	if _, err := os.Stat(joe.sessionFile()); !os.IsNotExist(err) {
		t.Errorf("after the logout the file is still there: %v", err)
	}
}

func TestLogoutThatDoesNotReachTheNodeKeepsTheSession(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	if got := joe.login(joe.approveAs(claims{"groups": []string{"family"}})); got.Code != 0 {
		t.Fatalf("the login gave %+v", got)
	}
	node.Stop()
	if got := joe.run("logout"); got.Code != 1 || !strings.Contains(got.Stderr, "still works") {
		t.Errorf("the logout gave %+v", got)
	}
	if _, err := os.Stat(joe.sessionFile()); err != nil {
		t.Error(err)
	}
}

// The test reads the value of the session on its way through a proxy, because nothing
// else shows whether the server still accepts it.
func TestSessionThatCannotBeStoredIsEndedOnTheServer(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	target, err := url.Parse(node.URL())
	if err != nil {
		t.Fatal(err)
	}
	values := make(chan string, 1)
	proxy := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		ModifyResponse: func(r *http.Response) error {
			if r.StatusCode != http.StatusCreated {
				return nil
			}
			body, err := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var created client.CreatedSession
			if err := errors.Join(err, json.Unmarshal(body, &created)); err != nil {
				return err
			}
			values <- created.Value
			return nil
		},
	})
	proxy.TLS = serverTLS(t, node)
	proxy.StartTLS()
	defer proxy.Close()

	joe := newCommandLine(t, node, provider)
	joe.env = append(joe.env, "CADASTRE_URL="+proxy.URL)
	if err := os.WriteFile(filepath.Join(joe.home, ".config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := joe.login(joe.approveAs(claims{"groups": []string{"family"}})); got.Code != 1 || !strings.Contains(got.Stderr, "was not stored") {
		t.Fatalf("the login gave %+v", got)
	}
	select {
	case value := <-values:
		if code := statusCodeWith(t, node, value); code != http.StatusUnauthorized {
			t.Errorf("the session that was not stored gets %d", code)
		}
	default:
		t.Error("the server started no session")
	}
}

func TestLoginExplainsWhatIsMissing(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	provider := harness.NewIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	if got := joe.run("login"); got.Code != 1 || !strings.Contains(got.Stderr, "no identity provider is set") {
		t.Errorf("without an identity provider: %+v", got)
	}
	if got := joe.run("login", "-url", "https://admin:secret@192.0.2.1"); got.Code != 1 || !strings.Contains(got.Stderr, "password") || strings.Contains(got.Stderr, "secret") {
		t.Errorf("with a password in the address: %+v", got)
	}
	if got := joe.run("login", "-url", "http://192.0.2.1"); got.Code != 1 || !strings.Contains(got.Stderr, "https://") {
		t.Errorf("without TLS: %+v", got)
	}
	joe.env = []string{"HOME=" + joe.home}
	if got := joe.run("login"); got.Code != 1 || !strings.Contains(got.Stderr, "CADASTRE_URL") {
		t.Errorf("without an address: %+v", got)
	}
	if got := joe.run("logout", "now"); got.Code != 2 {
		t.Errorf("with an argument too many: %+v", got)
	}
}

func TestLoginSurvivesABriefFailureOfTheIdentityProvider(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	joe := newCommandLine(t, node, provider)
	got := joe.login(func(code string) {
		provider.Stumble()
		provider.Approve(code, claims{"groups": []string{"family"}})
	})
	if got.Code != 0 {
		t.Errorf("the login gave %+v", got)
	}
}

func TestLoginShowsNothingThatIsNotSafe(t *testing.T) {
	t.Parallel()
	node, _ := startWithIdentityProvider(t)
	for name, test := range map[string]struct {
		change func(*harness.IdentityProvider)
		says   string
	}{
		"a verification address without TLS": {func(p *harness.IdentityProvider) { p.VerificationURI = "http://id.example.com/activate" }, "verification address"},
		"a token address without TLS":        {func(p *harness.IdentityProvider) { p.TokenEndpoint = "http://id.example.com/token" }, "token address"},
		"a code that controls the terminal":  {func(p *harness.IdentityProvider) { p.UserCode = "A\x1b[2JB" }, "cannot be shown"},
	} {
		provider := harness.NewIdentityProvider(t)
		replaceIdentityProvider(t, node, mapping(provider))
		test.change(provider)
		if got := newCommandLine(t, node, provider).run("login"); got.Code != 1 || got.Stdout != "" || !strings.Contains(got.Stderr, test.says) || strings.Contains(got.Stderr, "\x1b") {
			t.Errorf("%s: the login gave %+v", name, got)
		}
	}
}

func TestLoginAsksForTheGroupsAsTheProviderOffersThem(t *testing.T) {
	t.Parallel()
	node, _ := startWithIdentityProvider(t)
	for name, scopes := range map[string][]string{
		"nothing said about scopes": nil,
		"a scope for groups":        {"openid", "groups"},
		"no scope for groups":       {"openid", "email"},
	} {
		provider := harness.NewIdentityProvider(t)
		provider.Scopes = scopes
		replaceIdentityProvider(t, node, mapping(provider))
		joe := newCommandLine(t, node, provider)
		if got := joe.login(joe.approveAs(claims{"groups": []string{"dns_admins"}})); got.Code != 0 || !strings.Contains(got.Stdout, "role admin") {
			t.Errorf("%s: the login gave %+v", name, got)
		}
	}
}
