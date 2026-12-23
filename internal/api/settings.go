package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

const clientAccessID = "client-access"

type UpstreamSettings struct {
	Name             string        `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"quad9" doc:"What people call the upstream. No other upstream has it. Upstreams are asked in the order of their names."`
	Address          string        `json:"address" example:"9.9.9.9" doc:"The server's IP address, with a port if that is not the usual one, such as 192.0.2.53:5353 or [2001:db8::53]:5353. The usual ports are 53 for plain, 853 for dot and 443 for doh."`
	Protocol         wire.Protocol `json:"protocol" required:"false" enum:"plain,dot,doh" default:"plain" doc:"How to ask the server: plain DNS, DNS over TLS (dot), or DNS over HTTPS (doh). Cadastre never uses another one instead."`
	TLSName          string        `json:"tls_name,omitempty" minLength:"1" maxLength:"253" example:"dns.quad9.net" doc:"The host name that the server's certificate must have. dot and doh need it, and plain does not take it."`
	Path             string        `json:"path,omitempty" minLength:"1" maxLength:"2000" example:"/dns-query" doc:"The path of the server's URL, for doh only. Left out, it is /dns-query."`
	MixWithEncrypted bool          `json:"mix_with_encrypted" required:"false" default:"false" doc:"Whether to ask this plain upstream even while there are encrypted ones. Otherwise it is left out as long as there is one. It is about default upstreams, so neither an encrypted upstream nor one with only_for_rules can set it."`
	OnlyForRules     bool          `json:"only_for_rules" required:"false" default:"false" doc:"Whether to ask this upstream only for the domains of forwarding rules that name it. Otherwise it is a default upstream, which is asked for every name that no rule covers."`
}

type Upstream struct {
	ID string `json:"id" doc:"Never changes."`
	UpstreamSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the upstream or took it over. Nobody else can change or delete it."`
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
	Owner *Owner `json:"owner,omitempty" doc:"Who set the ranges or took them over. Nobody else can change or reset them. The defaults have no owner, and anyone can replace them."`
}

func registerSettings(api huma.API, node *cluster.Node) {
	const (
		upstreamsURL            = "/v1/upstreams"
		upstreamURL             = upstreamsURL + "/{upstream_id}"
		upstreamTakeoverURL     = upstreamURL + "/takeover"
		clientAccessURL         = "/v1/client-access"
		clientAccessTakeoverURL = clientAccessURL + "/takeover"
	)

	registerProtected(api, newOperation("list-upstreams", http.MethodGet, upstreamsURL, "Every upstream, in the order of their names", "Upstreams"),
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
		func(ctx context.Context, in *body[UpstreamSettings]) (*created[Upstream], error) {
			id := newID()
			upstream, err := changeUpstream(ctx, node, settings.CreateUpstream, id, in.Body)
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
		func(ctx context.Context, in *struct {
			UpstreamPath
			Body UpstreamSettings
		}) (*body[Upstream], error) {
			return changeUpstream(ctx, node, settings.ReplaceUpstream, in.UpstreamID, in.Body)
		})

	registerProtected(api, described(newOperation("delete-upstream", http.MethodDelete, upstreamURL, "Delete an upstream", "Upstreams", http.StatusNotFound, http.StatusConflict),
		"It is a conflict while a forwarding rule names the upstream, with the `type` `"+string(problem.UpstreamInRule)+"`."),
		func(ctx context.Context, in *UpstreamPath) (*struct{}, error) {
			_, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.DeleteUpstream, Upstream: &settings.Upstream{ID: in.UpstreamID}})
			return nil, toHTTP(err)
		})

	registerProtected(api, described(newOperation("take-over-upstream", http.MethodPost, upstreamTakeoverURL, "Become an upstream's owner", "Upstreams", http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *UpstreamPath) (*body[Upstream], error) {
			applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.TakeOverUpstream, Upstream: &settings.Upstream{ID: in.UpstreamID}})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[Upstream]{fromUpstream(*applied.Upstream)}, nil
		})

	registerProtected(api, newOperation("get-client-access", http.MethodGet, clientAccessURL, "Which clients may ask", "Client access"),
		func(context.Context, *struct{}) (*body[ClientAccess], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[ClientAccess]{fromClientAccess(store.ClientAccess())}, nil
		})

	create := newOperation("create-client-access", http.MethodPost, clientAccessURL, "Set which clients may ask, unless it is already set", "Client access", http.StatusConflict)
	create.DefaultStatus = http.StatusCreated
	create.Description = "Replaces the defaults. It is a conflict if anything has replaced them already, even with the same ranges."
	registerProtected(api, create,
		func(ctx context.Context, in *body[ClientAccessSettings]) (*body[ClientAccess], error) {
			return changeClientAccess(ctx, node, settings.CreateClientAccess, in.Body)
		})

	registerProtected(api, newOperation("replace-client-access", http.MethodPut, clientAccessURL, "Replace which clients may ask", "Client access", http.StatusConflict),
		func(ctx context.Context, in *body[ClientAccessSettings]) (*body[ClientAccess], error) {
			return changeClientAccess(ctx, node, settings.ReplaceClientAccess, in.Body)
		})

	reset := newOperation("reset-client-access", http.MethodDelete, clientAccessURL, "Allow the default clients again", "Client access", http.StatusConflict)
	reset.Description = "By default, private, loopback, link-local and Tailscale (100.64.0.0/10) addresses may ask."
	registerProtected(api, reset,
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			_, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.ResetClientAccess})
			return nil, toHTTP(err)
		})

	registerProtected(api, described(newOperation("take-over-client-access", http.MethodPost, clientAccessTakeoverURL, "Become the owner of client access", "Client access", http.StatusNotFound), takeoverText+" It is not found while the defaults apply, because they have no owner."),
		func(ctx context.Context, _ *struct{}) (*body[ClientAccess], error) {
			applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.TakeOverClientAccess})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[ClientAccess]{fromClientAccess(*applied.ClientAccess)}, nil
		})
}

func changeUpstream(ctx context.Context, node *cluster.Node, operation settings.Operation, id string, wanted UpstreamSettings) (*body[Upstream], error) {
	applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: operation, Upstream: &settings.Upstream{
		ID: id, Name: wanted.Name, Address: wanted.Address,
		Protocol: wanted.Protocol, TLSName: wanted.TLSName, Path: wanted.Path, MixWithEncrypted: wanted.MixWithEncrypted, OnlyForRules: wanted.OnlyForRules,
	}})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[Upstream]{fromUpstream(*applied.Upstream)}, nil
}

func changeClientAccess(ctx context.Context, node *cluster.Node, operation settings.Operation, wanted ClientAccessSettings) (*body[ClientAccess], error) {
	applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{
		Operation:    operation,
		ClientAccess: &settings.ClientAccess{AllowedRanges: wanted.AllowedRanges},
	})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[ClientAccess]{fromClientAccess(*applied.ClientAccess)}, nil
}

func fromUpstream(u settings.Upstream) Upstream {
	return Upstream{u.ID, UpstreamSettings{
		Name: u.Name, Address: u.Address,
		Protocol: u.Protocol, TLSName: u.TLSName, Path: u.Path, MixWithEncrypted: u.MixWithEncrypted, OnlyForRules: u.OnlyForRules,
	}, fromOwner(u.Owner)}
}

func fromClientAccess(a settings.ClientAccess) ClientAccess {
	return ClientAccess{clientAccessID, ClientAccessSettings{a.AllowedRanges}, fromOwner(a.Owner)}
}
