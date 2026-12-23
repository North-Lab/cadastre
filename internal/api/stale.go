package api

import (
	"context"
	"net/http"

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
	const (
		tag         = "Stale answers"
		url         = "/v1/stale-answers"
		takeoverURL = url + "/takeover"
	)
	change := func(ctx context.Context, change settings.Change) (*body[StaleAnswers], error) {
		return changeWith(ctx, node.ChangeSettings, change, func(c settings.Change) StaleAnswers { return fromStaleAnswers(*c.StaleAnswers) })
	}

	registerProtected(api, newOperation("get-stale-answers", http.MethodGet, url, "How long an answer may be used after its TTL", tag),
		func(context.Context, *struct{}) (*body[StaleAnswers], error) {
			return readFrom(node.Settings, func(store settings.Reader) (StaleAnswers, error) {
				return fromStaleAnswers(store.StaleAnswers()), nil
			})
		})

	create := described(newOperation("create-stale-answers", http.MethodPost, url, "Set how long an answer may be used after its TTL, unless that is already set", tag, http.StatusConflict),
		"Replaces the default. It is a conflict if anything has replaced it already, even with the same age.")
	create.DefaultStatus = http.StatusCreated
	registerProtected(api, create,
		func(ctx context.Context, in *body[StaleAnswersSettings]) (*body[StaleAnswers], error) {
			return change(ctx, settings.Change{Operation: settings.CreateStaleAnswers, StaleAnswers: &settings.StaleAnswers{MaxAge: in.Body.MaxAge}})
		})

	registerProtected(api, newOperation("replace-stale-answers", http.MethodPut, url, "Replace how long an answer may be used after its TTL", tag, http.StatusConflict),
		func(ctx context.Context, in *body[StaleAnswersSettings]) (*body[StaleAnswers], error) {
			return change(ctx, settings.Change{Operation: settings.ReplaceStaleAnswers, StaleAnswers: &settings.StaleAnswers{MaxAge: in.Body.MaxAge}})
		})

	registerProtected(api, described(newOperation("reset-stale-answers", http.MethodDelete, url, "Go back to the default age", tag, http.StatusConflict), "By default, an answer may be used for 1 day after its TTL."),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeSettings, settings.Change{Operation: settings.ResetStaleAnswers})
		})

	registerProtected(api, described(newOperation("take-over-stale-answers", http.MethodPost, takeoverURL, "Become the owner of the setting for stale answers", tag, http.StatusNotFound), takeoverText+" It is not found while the default applies, because that has no owner."),
		func(ctx context.Context, _ *struct{}) (*body[StaleAnswers], error) {
			return change(ctx, settings.Change{Operation: settings.TakeOverStaleAnswers})
		})
}

func fromStaleAnswers(a settings.StaleAnswers) StaleAnswers {
	return StaleAnswers{settings.StaleAnswersID, StaleAnswersSettings{a.MaxAge}, fromOwner(a.Owner)}
}
