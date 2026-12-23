// Package api is the management API.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/North-Lab/cadastre/internal/blocklists"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/snapshots"
	"github.com/North-Lab/cadastre/internal/vrrp"
)

type Options struct {
	Node *cluster.Node
	// Log can be nil.
	Log                *slog.Logger
	Version            string
	EmergencyAdminHash string
	Blocklists         *blocklists.Keeper
	VirtualIPs         *vrrp.Manager
	Snapshots          *snapshots.Keeper
	// Transport carries the requests to the identity provider.
	Transport http.RoundTripper
}

// New returns the API's handler. Every request needs credentials except those
// for the operations registered as public.
func New(options Options) http.Handler {
	if options.Log == nil {
		options.Log = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	_, exempt := register(mux, options)
	return newAuthenticator(options, exempt).require(mux)
}

// Document returns the OpenAPI document that describes the API, as YAML.
func Document() ([]byte, error) {
	api, _ := register(http.NewServeMux(), Options{})
	return api.OpenAPI().YAML()
}

func register(mux *http.ServeMux, options Options) (huma.API, *exceptions) {
	config := huma.DefaultConfig("Cadastre", "1")
	config.OpenAPIPath, config.DocsPath, config.SchemasPath = "", "", ""
	// The default hook adds a $schema field to every body, so a read would not
	// return exactly what was written (ADR 0006).
	config.CreateHooks = nil
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		emergencyAdminScheme: {Type: "http", Scheme: "basic", Description: "The emergency admin, whose user name is `" + emergencyAdminUser + "`."},
		apiTokenScheme:       {Type: "http", Scheme: "bearer", Description: "An API token. A read-only one gets 403 for any change."},
		sessionScheme:        {Type: "http", Scheme: "bearer", Description: "The session of someone who logged in with the identity provider. A read-only one gets 403 for any change except logging out."},
	}
	api := humago.New(mux, config)
	exempt := &exceptions{public: operations{}, everyRole: operations{}}

	registerPublic(api, exempt, huma.Operation{
		OperationID: "get-health",
		Method:      http.MethodGet,
		Path:        "/v1/health",
		Summary:     "Whether the node is working",
		Description: "About this node only. A node without a leader still answers from its last known state, so it is healthy; `/v1/status` names the leader.",
	}, func(context.Context, *struct{}) (*body[Health], error) {
		return &body[Health]{Health{Status: "ok"}}, nil
	})

	registerPublic(api, exempt, huma.Operation{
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
	registerQueryLog(api, options.Node)
	registerNetworks(api, options.Node)
	registerClientGroups(api, options.Node)
	registerFilteringPolicies(api, options.Node)
	registerDefaultFilteringPolicy(api, options.Node)
	registerBlocklists(api, options.Node, options.Blocklists)
	registerVirtualIPs(api, options.Node, options.VirtualIPs)
	registerTokens(api, options.Node)
	registerIdentity(api, exempt, options)
	registerUpdateKeys(api, options.Node)
	registerNodes(api, options.Node)
	registerAudit(api, options.Node)
	registerSnapshots(api, options.Node, options.Snapshots)

	return api, exempt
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
	Quorum   bool         `json:"quorum" doc:"Whether enough nodes reach each other and can take changes, as far as this one knows. Without a quorum it answers from its last known state, and takes no changes."`
	Format   FormatStatus `json:"format"`
	Nodes    []NodeStatus `json:"nodes" nullable:"false" doc:"Every node in the cluster."`
}

// FormatStatus shows where an upgrade of the cluster is.
type FormatStatus struct {
	InUse int    `json:"in_use" example:"1" doc:"The format of what the nodes share. An older version of Cadastre that cannot read it cannot take part."`
	Waits string `json:"waits,omitempty" doc:"What the next format waits for, once a node can read that. Only the leader knows everything. Absent if there is nothing to start."`
}

type NodeStatus struct {
	ID string `json:"id"`
}

// Owner is a pointer in the objects that have one, because those from before
// Cadastre recorded owners have none.
type Owner struct {
	Kind string `json:"kind" example:"api-token" doc:"What the owner is: emergency-admin, api-token, update-key or person. The writer of an audit entry can also be a join-token, by its ID, or a node, for what it did by itself. Later versions have more kinds."`
	Name string `json:"name" example:"opentofu" doc:"Which one of its kind, such as the name of the API token. For a person it is the identity provider's issuer, a #, and its stable subject for them."`
}

func fromOwner(o owners.Owner) *Owner {
	if o == (owners.Owner{}) {
		return nil
	}
	return &Owner{string(o.Kind), o.Name}
}

func newStatus(s cluster.Status) Status {
	status := Status{NodeID: s.NodeID, LeaderID: s.LeaderID, Quorum: s.HasQuorum, Format: FormatStatus{s.Format.InUse.Number, s.Format.Waits}, Nodes: []NodeStatus{}}
	for _, id := range s.NodeIDs {
		status.Nodes = append(status.Nodes, NodeStatus{ID: id})
	}
	return status
}

// registerPublic adds an operation that needs no credentials.
func registerPublic[I, O any](api huma.API, exempt *exceptions, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	exempt.public.add(operation)
	huma.Register(api, operation, handler)
}

func registerProtected[I, O any](api huma.API, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	operation.Errors = append(operation.Errors, http.StatusForbidden)
	registerWithCredentials(api, operation, handler)
}

// registerForEveryRole adds a change that needs credentials, but not the admin role.
func registerForEveryRole[I, O any](api huma.API, exempt *exceptions, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	exempt.everyRole.add(operation)
	registerWithCredentials(api, operation, handler)
}

func registerWithCredentials[I, O any](api huma.API, operation huma.Operation, handler func(context.Context, *I) (*O, error)) {
	operation.Security = []map[string][]string{{emergencyAdminScheme: {}}, {apiTokenScheme: {}}, {sessionScheme: {}}}
	operation.Errors = append(operation.Errors, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	huma.Register(api, operation, handler)
}

const takeoverText = "Makes the sender the owner, whoever that was before, and changes nothing else. Only the owner can change or delete the object: anyone else gets 409 with the `type` `" + string(problem.NotOwner) + "`. Repeating the request changes nothing."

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
