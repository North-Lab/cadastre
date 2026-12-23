// Package api is the management API.
package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/North-Lab/cadastre/internal/cluster"
)

type Options struct {
	Node    *cluster.Node
	Version string
	// EmergencyAdminHash is the emergency admin's password hash.
	EmergencyAdminHash string
}

// New returns the API's handler. Every request needs credentials except those
// for the operations registered as public.
func New(options Options) http.Handler {
	mux := http.NewServeMux()
	_, public := register(mux, options)
	return newAuthenticator(options.EmergencyAdminHash, public).require(mux)
}

// Document returns the OpenAPI document that describes the API, as YAML.
func Document() ([]byte, error) {
	api, _ := register(http.NewServeMux(), Options{})
	return api.OpenAPI().YAML()
}

func register(mux *http.ServeMux, options Options) (huma.API, map[string]bool) {
	config := huma.DefaultConfig("Cadastre", "1")
	config.OpenAPIPath, config.DocsPath, config.SchemasPath = "", "", ""
	// The default hook adds a $schema field to every body, so a read would not
	// return exactly what was written (ADR 0006).
	config.CreateHooks = nil
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"emergencyAdmin": {Type: "http", Scheme: "basic", Description: "The emergency admin, whose user name is `admin`."},
	}
	api := humago.New(mux, config)
	public := map[string]bool{}

	registerPublic(api, public, huma.Operation{
		OperationID: "get-health",
		Method:      http.MethodGet,
		Path:        "/v1/health",
		Summary:     "Whether the node is working",
		Description: "Answers 503 while the node knows of no leader.",
		Errors:      []int{http.StatusServiceUnavailable},
	}, func(context.Context, *struct{}) (*body[Health], error) {
		if options.Node.Status().LeaderID == "" {
			return nil, huma.Error503ServiceUnavailable("the cluster has no leader")
		}
		return &body[Health]{Health{Status: "ok"}}, nil
	})

	registerPublic(api, public, huma.Operation{
		OperationID: "get-version",
		Method:      http.MethodGet,
		Path:        "/v1/version",
		Summary:     "The version of Cadastre the node runs",
	}, func(context.Context, *struct{}) (*body[Version], error) {
		return &body[Version]{Version{Version: options.Version}}, nil
	})

	registerProtected(api, huma.Operation{
		OperationID: "get-status",
		Method:      http.MethodGet,
		Path:        "/v1/status",
		Summary:     "The cluster as this node sees it",
	}, func(context.Context, *struct{}) (*body[Status], error) {
		return &body[Status]{newStatus(options.Node.Status())}, nil
	})

	return api, public
}

type body[T any] struct{ Body T }

type Health struct {
	Status string `json:"status" enum:"ok"`
}

type Version struct {
	Version string `json:"version" example:"v0.1.0"`
}

type Status struct {
	NodeID   string       `json:"node_id" doc:"The node that answered."`
	LeaderID string       `json:"leader_id,omitempty" doc:"The node that leads the cluster. Absent while there is none."`
	Nodes    []NodeStatus `json:"nodes" nullable:"false" doc:"Every node in the cluster."`
}

type NodeStatus struct {
	ID string `json:"id"`
}

func newStatus(s cluster.Status) Status {
	status := Status{NodeID: s.NodeID, LeaderID: s.LeaderID, Nodes: []NodeStatus{}}
	for _, id := range s.NodeIDs {
		status.Nodes = append(status.Nodes, NodeStatus{ID: id})
	}
	return status
}

func registerPublic[I, O any](api huma.API, public map[string]bool, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	public[operation.Method+" "+operation.Path] = true
	huma.Register(api, operation, handler)
}

func registerProtected[I, O any](api huma.API, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	operation.Security = []map[string][]string{{"emergencyAdmin": {}}}
	operation.Errors = append(operation.Errors, http.StatusUnauthorized)
	huma.Register(api, operation, handler)
}
