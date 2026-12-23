package lookup_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/lookup"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Resolvers must not ask others for these names (RFC 6761, section 6.3).
func TestLocalhostIsThisMachineWithoutAsking(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client := http.Client{Transport: lookup.Transport(func(q wire.Query) wire.Response {
		t.Errorf("the resolver was asked for %s", q.Name)
		return wire.Response{Code: wire.NameError}
	})}
	for _, host := range []string{"localhost", "LocalHost.", "proxy.localhost"} {
		response, err := client.Get(strings.Replace(server.URL, "127.0.0.1", host, 1))
		if err != nil {
			t.Errorf("%s: %v", host, err)
			continue
		}
		response.Body.Close()
	}
}
