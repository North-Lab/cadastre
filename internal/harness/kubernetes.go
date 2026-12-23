package harness

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Kubernetes is an API server with one Gateway, named edge in the namespace
// gateways, and the HTTPRoutes that a test gives it.
type Kubernetes struct {
	URL string

	mu      sync.Mutex
	address string
	routes  []HTTPRoute
}

type HTTPRoute struct {
	Host string
	// TTL is the annotation for external-dns, if it is not empty.
	TTL string
}

type object = map[string]any

func NewKubernetes(t testing.TB) *Kubernetes {
	k := &Kubernetes{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces", list("v1", "Namespace", func() []object {
		return []object{{"metadata": object{"name": "gateways"}}, {"metadata": object{"name": "apps"}}}
	}))
	const group = "gateway.networking.k8s.io/v1"
	mux.HandleFunc("GET /apis/"+group+"/namespaces/gateways/gateways", list(group, "Gateway", k.gateways))
	mux.HandleFunc("GET /apis/"+group+"/httproutes", list(group, "HTTPRoute", k.httpRoutes))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	k.URL = server.URL
	return k
}

// Set replaces the address of the Gateway and all routes.
func (k *Kubernetes) Set(address string, routes ...HTTPRoute) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.address, k.routes = address, routes
}

func (k *Kubernetes) gateways() []object {
	k.mu.Lock()
	defer k.mu.Unlock()
	return []object{{
		"metadata": object{"name": "edge", "namespace": "gateways"},
		"spec": object{"listeners": []object{{
			"name": "https", "protocol": "HTTPS", "port": 443,
			"allowedRoutes": object{"namespaces": object{"from": "All"}},
		}}},
		"status": object{"addresses": []object{{"type": "IPAddress", "value": k.address}}},
	}}
}

func (k *Kubernetes) httpRoutes() []object {
	k.mu.Lock()
	defer k.mu.Unlock()
	var all []object
	for _, r := range k.routes {
		annotations := object{}
		if r.TTL != "" {
			annotations["external-dns.kubernetes.io/ttl"] = r.TTL
		}
		parent := object{"name": "edge", "namespace": "gateways", "sectionName": "https"}
		all = append(all, object{
			"metadata": object{"name": r.Host, "namespace": "apps", "annotations": annotations},
			"spec":     object{"parentRefs": []object{parent}, "hostnames": []string{r.Host}},
			"status": object{"parents": []object{{
				"parentRef": parent, "controllerName": "example.com/gateway",
				"conditions": []object{{"type": "Accepted", "status": "True"}},
			}}},
		})
	}
	return all
}

func list(version, kind string, items func() []object) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("sendInitialEvents") != "" {
			http.Error(w, "this server cannot stream a list, so the client asks for it without a watch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("watch") != "" {
			w.WriteHeader(http.StatusOK)
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		json.NewEncoder(w).Encode(object{
			"apiVersion": version, "kind": kind + "List",
			"metadata": object{"resourceVersion": "1"}, "items": items(),
		})
	}
}
