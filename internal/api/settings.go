package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/settings"
)

const clientAccessID = "client-access"

type UpstreamSettings struct {
	Name    string `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"quad9" doc:"What people call the upstream. No other upstream has it. Upstreams are asked in the order of their names."`
	Address string `json:"address" example:"9.9.9.9" doc:"The server's IP address, with a port if that is not 53, such as 192.0.2.53:5353 or [2001:db8::53]:5353."`
}

type Upstream struct {
	ID string `json:"id" doc:"Never changes."`
	UpstreamSettings
}

type UpstreamList struct {
	Upstreams []Upstream `json:"upstreams" nullable:"false"`
}

type UpstreamPath struct {
	UpstreamID string `path:"upstream_id"`
}

type ClientAccessSettings struct {
	AllowedRanges []string `json:"allowed_ranges" minItems:"1" nullable:"false" example:"[\"192.168.0.0/16\"]" doc:"Address ranges, such as 192.0.2.0/24 or 2001:db8::/32. A client outside all of them is refused, for local zones too."`
}

type ClientAccess struct {
	ID string `json:"id" enum:"client-access" doc:"Always the same, because there is only one."`
	ClientAccessSettings
}

func registerSettings(api huma.API, node *cluster.Node) {
	const (
		upstreamsURL    = "/v1/upstreams"
		upstreamURL     = upstreamsURL + "/{upstream_id}"
		clientAccessURL = "/v1/client-access"
	)

	registerProtected(api, newOperation("list-upstreams", http.MethodGet, upstreamsURL, "Every upstream, in the order they are asked", "Upstreams"),
		func(context.Context, *struct{}) (*body[UpstreamList], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			list := UpstreamList{Upstreams: []Upstream{}}
			for _, u := range store.Upstreams() {
				list.Upstreams = append(list.Upstreams, fromUpstream(u))
			}
			return &body[UpstreamList]{list}, nil
		})

	registerProtected(api, creation[Upstream](api, newOperation("create-upstream", http.MethodPost, upstreamsURL, "Create an upstream", "Upstreams", http.StatusConflict)),
		func(_ context.Context, in *body[UpstreamSettings]) (*created[Upstream], error) {
			id := newID()
			upstream, err := changeUpstream(node, settings.CreateUpstream, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[Upstream]{creationStatus(id, upstream.Body.ID), upstream.Body}, nil
		})

	registerProtected(api, newOperation("get-upstream", http.MethodGet, upstreamURL, "One upstream", "Upstreams", http.StatusNotFound),
		func(_ context.Context, in *UpstreamPath) (*body[Upstream], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			u, err := store.Upstream(in.UpstreamID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[Upstream]{fromUpstream(u)}, nil
		})

	registerProtected(api, newOperation("replace-upstream", http.MethodPut, upstreamURL, "Replace an upstream's settings", "Upstreams", http.StatusNotFound, http.StatusConflict),
		func(_ context.Context, in *struct {
			UpstreamPath
			Body UpstreamSettings
		}) (*body[Upstream], error) {
			return changeUpstream(node, settings.ReplaceUpstream, in.UpstreamID, in.Body)
		})

	registerProtected(api, newOperation("delete-upstream", http.MethodDelete, upstreamURL, "Delete an upstream", "Upstreams", http.StatusNotFound),
		func(_ context.Context, in *UpstreamPath) (*struct{}, error) {
			_, err := node.ChangeSettings(settings.Change{Operation: settings.DeleteUpstream, Upstream: &settings.Upstream{ID: in.UpstreamID}})
			return nil, toHTTP(err)
		})

	registerProtected(api, newOperation("get-client-access", http.MethodGet, clientAccessURL, "Which clients may ask", "Client access"),
		func(context.Context, *struct{}) (*body[ClientAccess], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[ClientAccess]{fromClientAccess(store.ClientAccess())}, nil
		})

	creation := newOperation("create-client-access", http.MethodPost, clientAccessURL, "Set which clients may ask, unless it is already set", "Client access", http.StatusConflict)
	creation.DefaultStatus = http.StatusCreated
	creation.Description = "Replaces the defaults. It is a conflict if anything has replaced them already, even with the same ranges."
	registerProtected(api, creation,
		func(_ context.Context, in *body[ClientAccessSettings]) (*body[ClientAccess], error) {
			return changeClientAccess(node, settings.CreateClientAccess, in.Body)
		})

	registerProtected(api, newOperation("replace-client-access", http.MethodPut, clientAccessURL, "Replace which clients may ask", "Client access"),
		func(_ context.Context, in *body[ClientAccessSettings]) (*body[ClientAccess], error) {
			return changeClientAccess(node, settings.ReplaceClientAccess, in.Body)
		})

	reset := newOperation("reset-client-access", http.MethodDelete, clientAccessURL, "Allow the default clients again", "Client access")
	reset.Description = "By default, private, loopback, link-local and Tailscale (100.64.0.0/10) addresses may ask."
	registerProtected(api, reset,
		func(context.Context, *struct{}) (*struct{}, error) {
			_, err := node.ChangeSettings(settings.Change{Operation: settings.ResetClientAccess})
			return nil, toHTTP(err)
		})
}

func changeUpstream(node *cluster.Node, operation settings.Operation, id string, wanted UpstreamSettings) (*body[Upstream], error) {
	applied, err := node.ChangeSettings(settings.Change{Operation: operation, Upstream: &settings.Upstream{
		ID: id, Name: wanted.Name, Address: wanted.Address,
	}})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[Upstream]{fromUpstream(*applied.Upstream)}, nil
}

func changeClientAccess(node *cluster.Node, operation settings.Operation, wanted ClientAccessSettings) (*body[ClientAccess], error) {
	applied, err := node.ChangeSettings(settings.Change{
		Operation:    operation,
		ClientAccess: &settings.ClientAccess{AllowedRanges: wanted.AllowedRanges},
	})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[ClientAccess]{fromClientAccess(*applied.ClientAccess)}, nil
}

func fromUpstream(u settings.Upstream) Upstream {
	return Upstream{u.ID, UpstreamSettings{u.Name, u.Address}}
}

func fromClientAccess(a settings.ClientAccess) ClientAccess {
	return ClientAccess{clientAccessID, ClientAccessSettings{a.AllowedRanges}}
}
