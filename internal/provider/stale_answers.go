package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const staleAnswersID = string(client.StaleAnswersIdStaleAnswers)

// staleAnswersResource always exists, as clientAccessResource does.
type staleAnswersResource struct{ configured }

type staleAnswersModel struct {
	ID       types.String `tfsdk:"id"`
	MaxAge   types.Int32  `tfsdk:"max_age"`
	Takeover types.Bool   `tfsdk:"takeover"`
}

func (r *staleAnswersResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_stale_answers"
}

func (r *staleAnswersResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "How long expired answers may be used while no upstream answers. There is only one, and deleting it brings back the default, which is 1 day.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Always " + staleAnswersID + ".",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"max_age":  schema.Int32Attribute{Required: true, Description: "For how many seconds after its TTL has ended an answer may still be used, up to 604800, which is 7 days. 0 means never."},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *staleAnswersResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *staleAnswersResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config staleAnswersModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	maxAge := checkSeconds(&resp.Diagnostics, "max_age", config.MaxAge)
	reportInvalid(&resp.Diagnostics, settings.StaleAnswers{MaxAge: maxAge}.Check())
}

// Create leaves it to the node to refuse when something else has set the age,
// as for client access.
func (r *staleAnswersResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan staleAnswersModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stale, err := call[client.StaleAnswers](r.api.CreateStaleAnswers(ctx, plan.settings()))
	if isConflict(err) {
		err = fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, staleAnswersID)
	}
	if err != nil {
		report(&resp.Diagnostics, "The setting for stale answers was not created", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newStaleAnswersModel(stale, plan.Takeover))...)
}

func (r *staleAnswersResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state staleAnswersModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stale, err := call[client.StaleAnswers](r.api.GetStaleAnswers(ctx))
	if err != nil {
		report(&resp.Diagnostics, "The setting for stale answers was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newStaleAnswersModel(stale, state.Takeover))...)
}

func (r *staleAnswersResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan staleAnswersModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	stale, err := changeOwned[client.StaleAnswers](plan.Takeover, r.takeOver(ctx), func() (*http.Response, error) {
		return r.api.ReplaceStaleAnswers(ctx, plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, "The setting for stale answers was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newStaleAnswersModel(stale, plan.Takeover))...)
}

func (r *staleAnswersResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state staleAnswersModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx), func() (*http.Response, error) { return r.api.ResetStaleAnswers(ctx) })
	if err != nil {
		report(&resp.Diagnostics, "The setting for stale answers was not reset to its default", err)
	}
}

func (r *staleAnswersResource) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.api.TakeOverStaleAnswers(ctx) }
}

func (r *staleAnswersResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "The setting for stale answers was not imported"
	if req.ID != staleAnswersID {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is only one, with the ID %s, not %q", staleAnswersID, req.ID))
		return
	}
	stale, err := call[client.StaleAnswers](r.api.GetStaleAnswers(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newStaleAnswersModel(stale, types.BoolNull()))...)
}

func (m staleAnswersModel) settings() client.StaleAnswersSettings {
	return client.StaleAnswersSettings{MaxAge: m.MaxAge.ValueInt32()}
}

func newStaleAnswersModel(a client.StaleAnswers, takeover types.Bool) staleAnswersModel {
	return staleAnswersModel{types.StringValue(string(a.Id)), types.Int32Value(a.MaxAge), takeover}
}
