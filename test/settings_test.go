package test

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func listUpstreams(t *testing.T, node *harness.Node) []client.Upstream {
	t.Helper()
	response, err := node.AdminClient().ListUpstreamsWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing upstreams answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.Upstreams
}

func allowedRanges(t *testing.T, node *harness.Node) []string {
	t.Helper()
	response, err := node.AdminClient().GetClientAccessWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("reading client access answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.AllowedRanges
}

func TestOnlyOneOfSeveralCreationsSetsClientAccess(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	defaults := allowedRanges(t, node)
	const writers = 8
	created := make(chan []string, writers)
	var creating sync.WaitGroup
	for i := range writers {
		creating.Go(func() {
			ranges := []string{"127.0.0.0/8", fmt.Sprintf("192.0.2.%d/32", i)}
			response, err := api.CreateClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: ranges})
			switch {
			case err != nil:
				t.Error(err)
			case response.JSON201 != nil:
				created <- response.JSON201.AllowedRanges
			case response.ApplicationproblemJSON409 == nil:
				t.Errorf("a creation answered %s: %s", response.Status(), response.Body)
			}
		})
	}
	creating.Wait()
	if len(created) != 1 {
		t.Fatalf("%d creations succeeded, want 1", len(created))
	}
	if got, want := allowedRanges(t, node), <-created; !reflect.DeepEqual(got, want) {
		t.Errorf("the ranges are %q, want %q", got, want)
	}

	explicit := client.ClientAccessSettings{AllowedRanges: defaults}
	if set, err := api.ReplaceClientAccessWithResponse(t.Context(), explicit); err != nil || set.JSON200 == nil {
		t.Fatalf("setting the default ranges answered %s, %v", set.Body, err)
	}
	if again, err := api.CreateClientAccessWithResponse(t.Context(), explicit); err != nil || again.ApplicationproblemJSON409 == nil {
		t.Errorf("creating what someone set to the default ranges answered %s, %v", again.Body, err)
	}
}

func TestUpstreamsAreAPIResourcesThatSurviveARestart(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	if got := listUpstreams(t, node); len(got) != 0 {
		t.Errorf("a new cluster has the upstreams %+v", got)
	}
	second := createUpstream(t, node, "second", "192.0.2.53")
	first := createUpstream(t, node, "first", "[2001:DB8::53]:5353")
	wanted := client.UpstreamSettings{Name: "second", Address: "192.0.2.53"}
	if again, err := api.CreateUpstreamWithResponse(t.Context(), wanted); err != nil || again.JSON200 == nil || !reflect.DeepEqual(*again.JSON200, second) {
		t.Errorf("creating the same upstream again answered %s, %v", again.Body, err)
	}
	wanted.Address = "192.0.2.54"
	if other, err := api.CreateUpstreamWithResponse(t.Context(), wanted); err != nil || other.ApplicationproblemJSON409 == nil {
		t.Errorf("another upstream of the same name answered %s, %v", other.Body, err)
	}
	if changed, err := api.ReplaceUpstreamWithResponse(t.Context(), second.Id, wanted); err != nil || changed.JSON200 == nil || changed.JSON200.Address != "192.0.2.54" {
		t.Errorf("a new address answered %s, %v", changed.Body, err)
	}
	second.Address = "192.0.2.54"
	if one, err := api.GetUpstreamWithResponse(t.Context(), second.Id); err != nil || one.JSON200 == nil || !reflect.DeepEqual(*one.JSON200, second) {
		t.Errorf("reading one upstream answered %s, %v", one.Body, err)
	}

	node.Restart()
	if got, want := listUpstreams(t, node), []client.Upstream{first, second}; !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the upstreams are %+v, want %+v", got, want)
	}
	api = node.AdminClient()
	for _, code := range []int{204, 404} {
		if response, err := api.DeleteUpstreamWithResponse(t.Context(), first.Id); err != nil || response.StatusCode() != code {
			t.Errorf("a deletion answered %s, %v, want %d", response.Status(), err, code)
		}
	}
	if got := listUpstreams(t, node); len(got) != 1 {
		t.Errorf("after a deletion the upstreams are %+v", got)
	}
	named := client.UpstreamSettings{Name: "third", Address: "dns.example.com"}
	if response, err := api.CreateUpstreamWithResponse(t.Context(), named); err != nil || response.StatusCode() != 422 || !strings.Contains(string(response.Body), "body.address") || !strings.Contains(string(response.Body), "not an IP address") {
		t.Errorf("an address that is a name answered %s, %v", response.Body, err)
	}
}

func TestEncryptedUpstreamNeedsATLSNameAndSurvivesARestart(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	dot, unknown, name := client.UpstreamSettingsProtocol("dot"), client.UpstreamSettingsProtocol("tls"), "dns.quad9.net"
	for field, wanted := range map[string]client.UpstreamSettings{
		"body.tls_name": {Name: "a", Address: "9.9.9.9", Protocol: &dot},
		"body.protocol": {Name: "a", Address: "9.9.9.9", Protocol: &unknown, TlsName: &name},
	} {
		response, err := node.AdminClient().CreateUpstreamWithResponse(t.Context(), wanted)
		if err != nil || response.StatusCode() != 422 || !strings.Contains(string(response.Body), field) {
			t.Errorf("want a fault in %s, got %s, %v", field, response.Body, err)
		}
	}
	created := createUpstreamWith(t, node, client.UpstreamSettings{Name: "a", Address: "9.9.9.9", Protocol: &dot, TlsName: &name})
	node.Restart()
	if got, want := listUpstreams(t, node), []client.Upstream{created}; !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the upstreams are %s, want %s", describe(got), describe(want))
	}
}
