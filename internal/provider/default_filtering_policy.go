package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

const defaultFilteringPolicyID = string(client.DefaultFilteringPolicyIdDefaultFilteringPolicy)

// defaultFilteringPolicyResource is the one filtering policy for clients in no
// client group. While there is none, it does not exist for OpenTofu.
type defaultFilteringPolicyResource struct{ configured }

type defaultFilteringPolicyModel struct {
	ID                types.String `tfsdk:"id"`
	FilteringPolicyID types.String `tfsdk:"filtering_policy_id"`
	Takeover          types.Bool   `tfsdk:"takeover"`
}

func (r *defaultFilteringPolicyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_default_filtering_policy"
}

func (r *defaultFilteringPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "The filtering policy for clients in no client group. There is only one, and without it nothing is filtered for them.",
		Attributes: map[string]schema.Attribute{
			"id":                  idAttribute("Always " + defaultFilteringPolicyID + "."),
			"filtering_policy_id": schema.StringAttribute{Required: true, Description: "The ID of the filtering policy."},
			"takeover":            takeoverAttribute(),
		},
	}
}

func (r *defaultFilteringPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *defaultFilteringPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config defaultFilteringPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, filtering.DefaultPolicy{PolicyID: config.FilteringPolicyID.ValueString()}.Check())
}

// Create leaves it to the node to refuse when something else has set the default
// (ADR 0006), because two creations at once could both find none here.
func (r *defaultFilteringPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan defaultFilteringPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := call[client.DefaultFilteringPolicy](r.api.CreateDefaultFilteringPolicy(ctx, plan.settings()))
	if isConflict(err) {
		err = fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, defaultFilteringPolicyID)
	}
	if err != nil {
		report(&resp.Diagnostics, "The default filtering policy was not created", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newDefaultFilteringPolicyModel(policy, plan.Takeover))...)
}

func (r *defaultFilteringPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state defaultFilteringPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := call[client.DefaultFilteringPolicy](r.api.GetDefaultFilteringPolicy(ctx))
	if err != nil {
		report(&resp.Diagnostics, "The default filtering policy was not read", err)
		return
	}
	if policy.FilteringPolicyId == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newDefaultFilteringPolicyModel(policy, state.Takeover))...)
}

func (r *defaultFilteringPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan defaultFilteringPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := changeOwned[client.DefaultFilteringPolicy](plan.Takeover, r.takeOver(ctx), func() (*http.Response, error) {
		return r.api.ReplaceDefaultFilteringPolicy(ctx, plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, "The default filtering policy was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newDefaultFilteringPolicyModel(policy, plan.Takeover))...)
}

func (r *defaultFilteringPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state defaultFilteringPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx), func() (*http.Response, error) { return r.api.ResetDefaultFilteringPolicy(ctx) })
	if err != nil {
		report(&resp.Diagnostics, "The default filtering policy was not reset", err)
	}
}

func (r *defaultFilteringPolicyResource) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.api.TakeOverDefaultFilteringPolicy(ctx) }
}

func (r *defaultFilteringPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "The default filtering policy was not imported"
	if req.ID != defaultFilteringPolicyID {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is only one, with the ID %s, not %q", defaultFilteringPolicyID, req.ID))
		return
	}
	policy, err := call[client.DefaultFilteringPolicy](r.api.GetDefaultFilteringPolicy(ctx))
	if err == nil && policy.FilteringPolicyId == nil {
		err = errors.New("nothing has set it")
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newDefaultFilteringPolicyModel(policy, types.BoolNull()))...)
}

func (m defaultFilteringPolicyModel) settings() client.DefaultFilteringPolicySettings {
	return client.DefaultFilteringPolicySettings{FilteringPolicyId: m.FilteringPolicyID.ValueString()}
}

func newDefaultFilteringPolicyModel(p client.DefaultFilteringPolicy, takeover types.Bool) defaultFilteringPolicyModel {
	return defaultFilteringPolicyModel{types.StringValue(string(p.Id)), types.StringPointerValue(p.FilteringPolicyId), takeover}
}
