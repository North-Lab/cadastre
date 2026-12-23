package test

import (
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// fakeUpstream remembers what it was asked.
type fakeUpstream struct {
	address string

	mu    sync.Mutex
	asked []harness.UpstreamQuery
}

// startUpstream answers each query with what answer returns, or not at all if
// that is nil.
func startUpstream(t *testing.T, answer func(harness.UpstreamQuery) *dnsmessage.Message) *fakeUpstream {
	t.Helper()
	u := &fakeUpstream{}
	u.address = harness.StartUpstream(t, u.recording(answer))
	return u
}

// recording leaves out the checks, whose number depends on the time.
func (u *fakeUpstream) recording(answer func(harness.UpstreamQuery) *dnsmessage.Message) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.IsCheck() {
			return answer(q)
		}
		u.mu.Lock()
		u.asked = append(u.asked, q)
		u.mu.Unlock()
		return answer(q)
	}
}

// queries returns what the upstream was asked so far.
func (u *fakeUpstream) queries() []harness.UpstreamQuery {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]harness.UpstreamQuery{}, u.asked...)
}

func (u *fakeUpstream) requireQueries(t *testing.T, after string, want int) {
	t.Helper()
	if got := u.queries(); len(got) != want {
		t.Errorf("%s: the upstream was asked %d times, want %d: %+v", after, len(got), want, got)
	}
}

func createUpstream(t *testing.T, node *harness.Node, name, address string) client.Upstream {
	t.Helper()
	return createUpstreamWith(t, node, client.UpstreamSettings{Name: name, Address: address})
}

func createUpstreamWith(t *testing.T, node *harness.Node, settings client.UpstreamSettings) client.Upstream {
	t.Helper()
	response, err := node.AdminClient().CreateUpstreamWithResponse(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating the upstream %s answered %s: %s", settings.Name, response.Status(), response.Body)
	}
	return *response.JSON201
}

func startForwarding(t *testing.T, answer func(harness.UpstreamQuery) *dnsmessage.Message) (*harness.Node, *fakeUpstream) {
	t.Helper()
	upstream := startUpstream(t, answer)
	node := harness.Start(t, harness.NewConfig(t))
	createUpstream(t, node, "fake", upstream.address)
	return node, upstream
}

func resource(name string, ttl uint32, body dnsmessage.ResourceBody) dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: ttl}, Body: body}
}

func addressRecord(name string, ttl uint32, last byte) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.AResource{A: [4]byte{192, 0, 2, last}})
}

func cname(name string, ttl uint32, target string) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(target)})
}

func soaRecord(name string, ttl, minimum uint32) dnsmessage.Resource {
	return resource(name, ttl, &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns." + name), MBox: dnsmessage.MustNewName("joe." + name), Serial: 1, MinTTL: minimum})
}

func rawRecord(name string, recordType dnsmessage.Type, ttl uint32, data string) dnsmessage.Resource {
	r := resource(name, ttl, &dnsmessage.UnknownResource{Type: recordType, Data: []byte(data)})
	return r
}
