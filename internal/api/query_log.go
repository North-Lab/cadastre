package api

import (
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
	registerSetting(api, node, setting[QueryLogSettings, QueryLog]{
		name: "query-log", tag: "Query log",
		get:       "Whether the nodes log each query",
		create:    "Set whether the nodes log each query, unless that is already set",
		replace:   "Replace whether the nodes log each query",
		reset:     "Go back to the default",
		takeOver:  "Become the owner of the setting for the query log",
		sameAgain: "setting",
		byDefault: "By default, no query is logged.",
		operations: settingOperations{
			create: settings.CreateQueryLog, replace: settings.ReplaceQueryLog, reset: settings.ResetQueryLog, takeOver: settings.TakeOverQueryLog,
		},
		read: func(store settings.Reader) QueryLog { return fromQueryLog(store.QueryLog()) },
		changeTo: func(wanted QueryLogSettings) settings.Change {
			return settings.Change{QueryLog: &settings.QueryLog{Enabled: wanted.Enabled}}
		},
		changed: func(c settings.Change) QueryLog { return fromQueryLog(*c.QueryLog) },
	})
}

func fromQueryLog(l settings.QueryLog) QueryLog {
	return QueryLog{settings.QueryLogID, QueryLogSettings{l.Enabled}, fromOwner(l.Owner)}
}
