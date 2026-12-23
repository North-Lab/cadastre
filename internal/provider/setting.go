package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

// settingModel is the OpenTofu side of a setting that there is only one of.
type settingModel[Settings, Object, Model any] interface {
	wantsTakeover() types.Bool
	settings() Settings
	// showing returns the model of what the API answered, and keeps what only
	// OpenTofu knows, such as takeover.
	showing(answered Object) Model
}

// settingAPI has the requests of the generated client for one setting.
type settingAPI[Settings any] struct {
	id string
	// subject is what messages call the setting, at the start of a sentence.
	subject string
	// defaults is what messages say that a deletion brings back.
	defaults             string
	create, replace      func(*client.Client, context.Context, Settings, ...client.RequestEditorFn) (*http.Response, error)
	get, reset, takeOver func(*client.Client, context.Context, ...client.RequestEditorFn) (*http.Response, error)
}

// settingResource is all of a resource but its schema and the check of its
// configuration. The setting always exists, so reading never finds it missing.
type settingResource[Model settingModel[Settings, Object, Model], Settings any, Object object] struct {
	configured
	requests settingAPI[Settings]
}

func setting[Model settingModel[Settings, Object, Model], Settings any, Object object](requests settingAPI[Settings]) settingResource[Model, Settings, Object] {
	return settingResource[Model, Settings, Object]{requests: requests}
}

func (r *settingResource[_, _, _]) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

// Create leaves it to the node to refuse when something else has made the setting
// (ADR 0006), because two creations at once could both find the default here.
func (r *settingResource[Model, _, Object]) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan Model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	created, err := call[Object](r.requests.create(r.api, ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, r.failed("created"), hintedSingletonImport(err, r.requests.id))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan.showing(created))...)
}

func (r *settingResource[Model, _, Object]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state Model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := call[Object](r.requests.get(r.api, ctx))
	if err != nil {
		report(&resp.Diagnostics, r.failed("read"), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state.showing(found))...)
}

func (r *settingResource[Model, _, Object]) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan Model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	replaced, err := changeOwned[Object](plan.wantsTakeover(), r.takeOver(ctx), func() (*http.Response, error) {
		return r.requests.replace(r.api, ctx, plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, r.failed("changed"), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan.showing(replaced))...)
}

func (r *settingResource[Model, _, _]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state Model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.wantsTakeover(), r.takeOver(ctx), func() (*http.Response, error) { return r.requests.reset(r.api, ctx) })
	if err != nil {
		report(&resp.Diagnostics, r.failed("reset to "+r.requests.defaults), err)
	}
}

func (r *settingResource[Model, _, Object]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if err := checkSettingID(r.requests.id, req.ID); err != nil {
		report(&resp.Diagnostics, r.failed("imported"), err)
		return
	}
	found, err := call[Object](r.requests.get(r.api, ctx))
	if err != nil {
		report(&resp.Diagnostics, r.failed("imported"), err)
		return
	}
	var unknown Model
	resp.Diagnostics.Append(resp.State.Set(ctx, unknown.showing(found))...)
}

func (r *settingResource[_, _, _]) failed(verb string) string {
	return r.requests.subject + " was not " + verb
}

func (r *settingResource[_, _, _]) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.requests.takeOver(r.api, ctx) }
}
