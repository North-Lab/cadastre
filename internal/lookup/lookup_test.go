package lookup_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/lookup"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestEveryAddressOfAHostIsTried(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		listen  string
		answers map[wire.Type][]string
	}{
		"the second IPv4 address":       {"127.0.0.1:0", map[wire.Type][]string{wire.TypeA: {"127.0.0.2", "127.0.0.1"}}},
		"only an IPv6 address":          {"[::1]:0", map[wire.Type][]string{wire.TypeAAAA: {"::1"}}},
		"IPv6 after an IPv4 that fails": {"[::1]:0", map[wire.Type][]string{wire.TypeA: {"127.0.0.2"}, wire.TypeAAAA: {"::1"}}},
	} {
		listener, err := net.Listen("tcp", test.listen)
		if err != nil {
			t.Logf("%s is not tested: %v", name, err)
			continue
		}
		server := httptest.NewUnstartedServer(http.NotFoundHandler())
		server.Listener.Close()
		server.Listener = listener
		server.Start()
		defer server.Close()
		client := http.Client{Transport: lookup.Transport(func(q wire.Query) wire.Response {
			var answer []wire.Record
			for _, address := range test.answers[q.Type] {
				data, err := wire.ParseData(q.Type, address)
				if err != nil {
					t.Error(err)
				}
				answer = append(answer, wire.Record{Name: q.Name, TTL: 60, Data: data})
			}
			return wire.Response{Answer: answer}
		})}
		_, port, _ := net.SplitHostPort(listener.Addr().String())
		response, err := client.Get("http://lists.example:" + port)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		response.Body.Close()
	}
}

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
