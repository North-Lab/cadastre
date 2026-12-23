package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/settings"
)

// setting describes a setting that there is only one of. It always exists: the
// default applies until someone replaces it.
type setting[Settings, Object any] struct {
	// name ends the path and the operation IDs.
	name, tag string
	// The summaries of the operations.
	get, create, replace, reset, takeOver string
	// sameAgain ends the sentence that creating it twice is a conflict "even with the same".
	sameAgain string
	// byDefault says what a reset brings back.
	byDefault string
	// onReplace says what else replacing it does. It can be empty.
	onReplace  string
	operations settingOperations
	read       func(settings.Reader) Object
	// changeTo returns a change to these settings, still without its operation.
	changeTo func(Settings) settings.Change
	changed  func(settings.Change) Object
}

type settingOperations struct{ create, replace, reset, takeOver settings.Operation }

func registerSetting[Settings, Object any](api huma.API, node *cluster.Node, s setting[Settings, Object]) {
	url := "/v1/" + s.name
	apply := func(ctx context.Context, operation settings.Operation, change settings.Change) (*body[Object], error) {
		change.Operation = operation
		return changeWith(ctx, node.ChangeSettings, change, s.changed)
	}

	registerProtected(api, newOperation("get-"+s.name, http.MethodGet, url, s.get, s.tag),
		func(context.Context, *struct{}) (*body[Object], error) {
			return readFrom(node.Settings, func(store settings.Reader) (Object, error) { return s.read(store), nil })
		})

	create := described(newOperation("create-"+s.name, http.MethodPost, url, s.create, s.tag, http.StatusConflict),
		"Replaces what applies by default. It is a conflict if anything has replaced that already, even with the same "+s.sameAgain+".")
	create.DefaultStatus = http.StatusCreated
	registerProtected(api, create,
		func(ctx context.Context, in *body[Settings]) (*body[Object], error) {
			return apply(ctx, s.operations.create, s.changeTo(in.Body))
		})

	registerProtected(api, described(newOperation("replace-"+s.name, http.MethodPut, url, s.replace, s.tag, http.StatusConflict), s.onReplace),
		func(ctx context.Context, in *body[Settings]) (*body[Object], error) {
			return apply(ctx, s.operations.replace, s.changeTo(in.Body))
		})

	registerProtected(api, described(newOperation("reset-"+s.name, http.MethodDelete, url, s.reset, s.tag, http.StatusConflict), s.byDefault),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeSettings, settings.Change{Operation: s.operations.reset})
		})

	registerProtected(api, described(newOperation("take-over-"+s.name, http.MethodPost, url+"/takeover", s.takeOver, s.tag, http.StatusNotFound), takeoverText+" It is not found while nobody has set it, because what applies by default has no owner."),
		func(ctx context.Context, _ *struct{}) (*body[Object], error) {
			return apply(ctx, s.operations.takeOver, settings.Change{})
		})
}
