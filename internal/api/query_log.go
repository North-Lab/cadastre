package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/settings"
)

type QueryLogSettings struct {
	Enabled bool `json:"enabled" doc:"Whether every node writes a line to its log for each query, with the client's address and the name that it asked for."`
}

type QueryLog struct {
	ID string `json:"id" enum:"query-log" doc:"Always the same, because there is only one."`
	QueryLogSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who set it or took it over. Nobody else can change or reset it. The default has no owner, and anyone can replace it."`
}

func registerQueryLog(api huma.API, node *cluster.Node) {
	const (
		tag         = "Query log"
		url         = "/v1/query-log"
		takeoverURL = url + "/takeover"
	)
	change := func(ctx context.Context, change settings.Change) (*body[QueryLog], error) {
		return changeWith(ctx, node.ChangeSettings, change, func(c settings.Change) QueryLog { return fromQueryLog(*c.QueryLog) })
	}

	registerProtected(api, newOperation("get-query-log", http.MethodGet, url, "Whether the nodes log each query", tag),
		func(context.Context, *struct{}) (*body[QueryLog], error) {
			return readFrom(node.Settings, func(store settings.Reader) (QueryLog, error) {
				return fromQueryLog(store.QueryLog()), nil
			})
		})

	create := described(newOperation("create-query-log", http.MethodPost, url, "Set whether the nodes log each query, unless that is already set", tag, http.StatusConflict),
		"Replaces the default. It is a conflict if anything has replaced it already, even with the same setting.")
	create.DefaultStatus = http.StatusCreated
	registerProtected(api, create,
		func(ctx context.Context, in *body[QueryLogSettings]) (*body[QueryLog], error) {
			return change(ctx, settings.Change{Operation: settings.CreateQueryLog, QueryLog: &settings.QueryLog{Enabled: in.Body.Enabled}})
		})

	registerProtected(api, newOperation("replace-query-log", http.MethodPut, url, "Replace whether the nodes log each query", tag, http.StatusConflict),
		func(ctx context.Context, in *body[QueryLogSettings]) (*body[QueryLog], error) {
			return change(ctx, settings.Change{Operation: settings.ReplaceQueryLog, QueryLog: &settings.QueryLog{Enabled: in.Body.Enabled}})
		})

	registerProtected(api, described(newOperation("reset-query-log", http.MethodDelete, url, "Go back to the default", tag, http.StatusConflict), "By default, no query is logged."),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeSettings, settings.Change{Operation: settings.ResetQueryLog})
		})

	registerProtected(api, described(newOperation("take-over-query-log", http.MethodPost, takeoverURL, "Become the owner of the setting for the query log", tag, http.StatusNotFound), takeoverText+" It is not found while the default applies, because that has no owner."),
		func(ctx context.Context, _ *struct{}) (*body[QueryLog], error) {
			return change(ctx, settings.Change{Operation: settings.TakeOverQueryLog})
		})
}

func fromQueryLog(l settings.QueryLog) QueryLog {
	return QueryLog{settings.QueryLogID, QueryLogSettings{l.Enabled}, fromOwner(l.Owner)}
}
