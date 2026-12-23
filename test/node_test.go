// Package test uses the real binary over the network, as clients do.
package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/harness"
)

func TestMain(m *testing.M) { harness.Main(m) }

func TestHealthAndVersionNeedNoCredentials(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))

	health, err := node.Client().GetHealthWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if health.JSON200 == nil || health.JSON200.Status != "ok" {
		t.Errorf("health answered %s: %s", health.Status(), health.Body)
	}
	version, err := node.Client().GetVersionWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	command := harness.Run(t, "", "version")
	if version.JSON200 == nil || "cadastre "+version.JSON200.Version+"\n" != command.Stdout {
		t.Errorf("version answered %s: %s, and the command printed %q", version.Status(), version.Body, command.Stdout)
	}
}

func TestEverythingElseNeedsCredentials(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	web := node.HTTPClient()

	for _, target := range []string{
		"GET /v1/status", "GET /", "GET /v1/unknown", "GET /openapi.yaml", "GET /docs",
		"POST /v1/health", "GET /v1/health/", "GET /v1//health",
	} {
		method, path, _ := strings.Cut(target, " ")
		request, err := http.NewRequestWithContext(t.Context(), method, node.URL()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := web.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized || response.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("%s answered %s with headers %v", target, response.Status, response.Header)
		}
	}

	for name, credentials := range map[string]client.ClientOption{
		"wrong password": harness.WithPassword(harness.AdminUser, "guess"),
		"empty password": harness.WithPassword(harness.AdminUser, ""),
		"wrong user":     harness.WithPassword("root", harness.AdminPassword),
	} {
		status, err := node.Client(credentials).GetStatusWithResponse(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if status.ApplicationproblemJSON401 == nil {
			t.Errorf("%s: status answered %s: %s", name, status.Status(), status.Body)
		}
	}
}

func TestStatusShowsAClusterOfOneAndSurvivesARestart(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.Set("node.id", "dns-1")
	node := harness.Start(t, config)

	leader := "dns-1"
	want := client.Status{NodeId: "dns-1", LeaderId: &leader, Quorum: true, Nodes: []client.NodeStatus{{Id: "dns-1"}}, Format: client.FormatStatus{InUse: formats.Newest}}
	if got := status(t, node); !reflect.DeepEqual(got, want) {
		t.Fatalf("status %+v, want %+v", got, want)
	}
	node.Restart()
	if got := status(t, node); !reflect.DeepEqual(got, want) {
		t.Fatalf("status after a restart %+v, want %+v", got, want)
	}
}

func status(t *testing.T, node *harness.Node) client.Status {
	t.Helper()
	response, err := node.AdminClient().GetStatusWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("status answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON200
}

func TestAPIAnswersOnEveryListenAddress(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	config.Set("api.listen", []string{"127.0.0.1:0", "127.0.0.1:0"})
	node := harness.Start(t, config)

	if len(node.Addresses) != 2 {
		t.Fatalf("listening on %v, want two addresses", node.Addresses)
	}
	for _, address := range node.Addresses {
		response, err := node.HTTPClient().Get("https://" + address + "/v1/health")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s answered %s", address, response.Status)
		}
	}
}

func TestHealthCanBeProbedWithHEAD(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	response, err := node.HTTPClient().Head(node.URL() + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status %s", response.Status)
	}
}
