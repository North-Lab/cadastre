package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

// namedModel is the OpenTofu side of an object with an ID and a name of its own.
type namedModel[Settings, Object, Model any] interface {
	keys() modelKeys
	settings(ctx context.Context, diags *diag.Diagnostics) Settings
	// showing returns the model of what the API answered, and keeps what only
	// OpenTofu knows, such as takeover.
	showing(ctx context.Context, answered Object, diags *diag.Diagnostics) Model
}

type modelKeys struct {
	id, name types.String
	takeover types.Bool
}

// namedAPI has the requests of the generated client for one kind of object.
type namedAPI[Settings, Object, List any] struct {
	// kind is what messages call the object.
	kind                  string
	create                func(*client.Client, context.Context, Settings, ...client.RequestEditorFn) (*http.Response, error)
	replace               func(*client.Client, context.Context, string, Settings, ...client.RequestEditorFn) (*http.Response, error)
	get, delete, takeOver func(*client.Client, context.Context, string, ...client.RequestEditorFn) (*http.Response, error)
	list                  func(*client.Client, context.Context, ...client.RequestEditorFn) (*http.Response, error)
	items                 func(List) []Object
	keys                  func(Object) (id, name string)
	// sameName is nil for names that must be equal.
	sameName func(a, b string) bool
}

// namedResource is all of a resource but its schema and the check of its
// configuration.
type namedResource[Model namedModel[Settings, Object, Model], Settings any, Object, List object] struct {
	configured
	requests namedAPI[Settings, Object, List]
}

func named[Model namedModel[Settings, Object, Model], Settings any, Object, List object](requests namedAPI[Settings, Object, List]) namedResource[Model, Settings, Object, List] {
	if requests.sameName == nil {
		requests.sameName = isEqual
	}
	return namedResource[Model, Settings, Object, List]{requests: requests}
}

func (r *namedResource[_, _, _, _]) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *namedResource[Model, _, Object, _]) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan Model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	created, err := call[Object](r.requests.create(r.api, ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, r.failed("created"), hintedImport(err, func() error {
			_, err := r.find(ctx, plan.keys().name.ValueString())
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan.showing(ctx, created, &resp.Diagnostics))...)
}

func (r *namedResource[Model, _, Object, _]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state Model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := call[Object](r.requests.get(r.api, ctx, state.keys().id.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, r.failed("read"), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state.showing(ctx, found, &resp.Diagnostics))...)
}

func (r *namedResource[Model, _, Object, _]) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan Model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	keys := plan.keys()
	replaced, err := changeOwned[Object](keys.takeover, r.takeOver(ctx, keys), func() (*http.Response, error) {
		return r.requests.replace(r.api, ctx, keys.id.ValueString(), wanted)
	})
	if err != nil {
		report(&resp.Diagnostics, r.failed("changed"), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan.showing(ctx, replaced, &resp.Diagnostics))...)
}

func (r *namedResource[Model, _, _, _]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state Model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	keys := state.keys()
	err := deleteOwned(keys.takeover, r.takeOver(ctx, keys), func() (*http.Response, error) {
		return r.requests.delete(r.api, ctx, keys.id.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, r.failed("deleted"), err)
	}
}

func (r *namedResource[Model, _, _, _]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	found, err := r.find(ctx, req.ID)
	if err != nil {
		report(&resp.Diagnostics, r.failed("imported"), err)
		return
	}
	var unknown Model
	resp.Diagnostics.Append(resp.State.Set(ctx, unknown.showing(ctx, found, &resp.Diagnostics))...)
}

func (r *namedResource[_, _, _, _]) failed(verb string) string {
	return "The " + r.requests.kind + " was not " + verb
}

func (r *namedResource[_, _, _, _]) takeOver(ctx context.Context, keys modelKeys) request {
	return func() (*http.Response, error) { return r.requests.takeOver(r.api, ctx, keys.id.ValueString()) }
}

func (r *namedResource[_, _, Object, List]) find(ctx context.Context, text string) (Object, error) {
	list, err := call[List](r.requests.list(r.api, ctx))
	if err != nil {
		var none Object
		return none, err
	}
	return findByIDOrName(r.requests.items(list), r.requests.kind, text, r.requests.keys, r.requests.sameName)
}
