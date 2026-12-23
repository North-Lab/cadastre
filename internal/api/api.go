// Package api is the management API.
package api

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
)

type Options struct {
	Node               *cluster.Node
	Version            string
	EmergencyAdminHash string
}

// New returns the API's handler. Every request needs credentials except those
// for the operations registered as public.
func New(options Options) http.Handler {
	mux := http.NewServeMux()
	_, public := register(mux, options)
	return newAuthenticator(options, public).require(mux)
}

// Document returns the OpenAPI document that describes the API, as YAML.
func Document() ([]byte, error) {
	api, _ := register(http.NewServeMux(), Options{})
	return api.OpenAPI().YAML()
}

func register(mux *http.ServeMux, options Options) (huma.API, publicOperations) {
	config := huma.DefaultConfig("Cadastre", "1")
	config.OpenAPIPath, config.DocsPath, config.SchemasPath = "", "", ""
	// The default hook adds a $schema field to every body, so a read would not
	// return exactly what was written (ADR 0006).
	config.CreateHooks = nil
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		emergencyAdminScheme: {Type: "http", Scheme: "basic", Description: "The emergency admin, whose user name is `" + emergencyAdminUser + "`."},
		apiTokenScheme:       {Type: "http", Scheme: "bearer", Description: "An API token. A read-only one gets 403 for any change."},
	}
	api := humago.New(mux, config)
	public := publicOperations{}

	registerPublic(api, public, huma.Operation{
		OperationID: "get-health",
		Method:      http.MethodGet,
		Path:        "/v1/health",
		Summary:     "Whether the node is working",
		Description: "About this node only. A node without a leader still answers from its last known state, so it is healthy; `/v1/status` names the leader.",
	}, func(context.Context, *struct{}) (*body[Health], error) {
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

	registerZones(api, options.Node)
	registerSettings(api, options.Node)
	registerForwardingRules(api, options.Node)
	registerStaleAnswers(api, options.Node)
	registerTokens(api, options.Node)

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

// Owner is a pointer in the objects that have one, because those from before
// Cadastre recorded owners have none.
type Owner struct {
	Kind string `json:"kind" example:"api-token" doc:"What the owner is: emergency-admin or api-token. Later versions have more kinds."`
	Name string `json:"name" example:"opentofu" doc:"Which one of its kind, such as the name of the API token."`
}

func fromOwner(o owners.Owner) *Owner {
	if o == (owners.Owner{}) {
		return nil
	}
	return &Owner{string(o.Kind), o.Name}
}

func newStatus(s cluster.Status) Status {
	status := Status{NodeID: s.NodeID, LeaderID: s.LeaderID, Nodes: []NodeStatus{}}
	for _, id := range s.NodeIDs {
		status.Nodes = append(status.Nodes, NodeStatus{ID: id})
	}
	return status
}

// registerPublic adds an operation that needs no credentials.
func registerPublic[I, O any](api huma.API, public publicOperations, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	public.add(operation)
	huma.Register(api, operation, handler)
}

func registerProtected[I, O any](api huma.API, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	operation.Security = []map[string][]string{{emergencyAdminScheme: {}}, {apiTokenScheme: {}}}
	operation.Errors = append(operation.Errors, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	if !changesNothing(operation.Method) {
		operation.Errors = append(operation.Errors, http.StatusForbidden)
	}
	huma.Register(api, operation, handler)
}

const takeoverText = "Makes the sender the owner, whoever that was before, and changes nothing else. Only the owner can change or delete the object: anyone else gets 409 with the `type` `" + string(problem.NotOwner) + "`. Repeating the request changes nothing."

func newID() string { return strings.ToLower(rand.Text()) }

func withType(answer huma.StatusError, t problem.Type) error {
	if model, ok := answer.(*huma.ErrorModel); ok {
		model.Type = string(t)
	}
	return answer
}

func toHTTP(err error) error {
	var refusal *problem.Problem
	switch {
	case err == nil:
		return nil
	case errors.Is(err, cluster.ErrUnavailable):
		return huma.Error503ServiceUnavailable(err.Error())
	case !errors.As(err, &refusal):
		return err
	}
	var details []error
	if refusal.Field != "" {
		details = append(details, &huma.ErrorDetail{Location: "body." + refusal.Field, Message: refusal.Reason})
	}
	switch refusal.Kind {
	case problem.NotFound:
		return huma.Error404NotFound(refusal.Reason, details...)
	case problem.Conflict:
		return withType(huma.Error409Conflict(refusal.Reason, details...), refusal.Type)
	default:
		return huma.Error422UnprocessableEntity(refusal.Reason, details...)
	}
}
