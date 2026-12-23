package api

import (
	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/settings"
)

type StaleAnswersSettings struct {
	MaxAge uint32 `json:"max_age" maximum:"604800" example:"86400" doc:"For how many seconds after its TTL has ended an answer may still be used while no upstream answers, up to 7 days. 0 means never."`
}

type StaleAnswers struct {
	ID string `json:"id" enum:"stale-answers" doc:"Always the same, because there is only one."`
	StaleAnswersSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who set the age or took it over. Nobody else can change or reset it. The default has no owner, and anyone can replace it."`
}

func registerStaleAnswers(api huma.API, node *cluster.Node) {
	registerSetting(api, node, setting[StaleAnswersSettings, StaleAnswers]{
		name: "stale-answers", tag: "Stale answers",
		get:       "How long an answer may be used after its TTL",
		create:    "Set how long an answer may be used after its TTL, unless that is already set",
		replace:   "Replace how long an answer may be used after its TTL",
		reset:     "Go back to the default age",
		takeOver:  "Become the owner of the setting for stale answers",
		sameAgain: "age",
		byDefault: "By default, an answer may be used for 1 day after its TTL.",
		operations: settingOperations{
			create: settings.CreateStaleAnswers, replace: settings.ReplaceStaleAnswers, reset: settings.ResetStaleAnswers, takeOver: settings.TakeOverStaleAnswers,
		},
		read: func(store settings.Reader) StaleAnswers { return fromStaleAnswers(store.StaleAnswers()) },
		changeTo: func(wanted StaleAnswersSettings) settings.Change {
			return settings.Change{StaleAnswers: &settings.StaleAnswers{MaxAge: wanted.MaxAge}}
		},
		changed: func(c settings.Change) StaleAnswers { return fromStaleAnswers(*c.StaleAnswers) },
	})
}

func fromStaleAnswers(a settings.StaleAnswers) StaleAnswers {
	return StaleAnswers{settings.StaleAnswersID, StaleAnswersSettings{a.MaxAge}, fromOwner(a.Owner)}
}
