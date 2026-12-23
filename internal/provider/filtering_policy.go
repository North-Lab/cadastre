package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

type filteringPolicyResource struct{ configured }

type filteringPolicyModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Block         types.Set    `tfsdk:"block"`
	Allow         types.Set    `tfsdk:"allow"`
	BlockedAnswer types.String `tfsdk:"blocked_answer"`
	Takeover      types.Bool   `tfsdk:"takeover"`
}

func (r *filteringPolicyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_filtering_policy"
}

func (r *filteringPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "What a client group is refused. It cannot be deleted while a client group has it or while it is the default.",
		Attributes: map[string]schema.Attribute{
			"id":    idAttribute("The filtering policy's ID in Cadastre, which never changes."),
			"name":  schema.StringAttribute{Required: true, Description: "What people call the filtering policy: letters, digits, dots, hyphens and underscores."},
			"block": textsAttribute("Domains to block. Each covers the domain and everything below it."),
			"allow": textsAttribute("Domains never to block. Each covers the domain and everything below it, and wins over every block entry."),
			"blocked_answer": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(string(filtering.ZeroAddress)),
				Description: "What a blocked name answers: zero-address is 0.0.0.0 or ::, and no data for other types. With nxdomain the name does not exist. The default is zero-address.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *filteringPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *filteringPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config filteringPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	wanted := filtering.Policy{
		Name: config.Name.ValueString(), Block: textsOf(ctx, config.Block, &resp.Diagnostics), Allow: textsOf(ctx, config.Allow, &resp.Diagnostics),
		BlockedAnswer: filtering.ZeroAddress,
	}
	if !config.BlockedAnswer.IsNull() {
		wanted.BlockedAnswer = filtering.BlockedAnswer(config.BlockedAnswer.ValueString())
	}
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (r *filteringPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan filteringPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := call[client.FilteringPolicy](r.api.CreateFilteringPolicy(ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, "The filtering policy was not created", hintedImport(err, func() error {
			_, err := r.find(ctx, wanted.Name)
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newFilteringPolicyModel(ctx, policy, plan.Takeover, &resp.Diagnostics))...)
}

func (r *filteringPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state filteringPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := call[client.FilteringPolicy](r.api.GetFilteringPolicy(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The filtering policy was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newFilteringPolicyModel(ctx, policy, state.Takeover, &resp.Diagnostics))...)
}

func (r *filteringPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan filteringPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	policy, err := changeOwned[client.FilteringPolicy](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceFilteringPolicy(ctx, plan.ID.ValueString(), wanted)
	})
	if err != nil {
		report(&resp.Diagnostics, "The filtering policy was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newFilteringPolicyModel(ctx, policy, plan.Takeover, &resp.Diagnostics))...)
}

func (r *filteringPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state filteringPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteFilteringPolicy(ctx, state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The filtering policy was not deleted", err)
	}
}

func (r *filteringPolicyResource) takeOver(ctx context.Context, m filteringPolicyModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverFilteringPolicy(ctx, m.ID.ValueString()) }
}

func (r *filteringPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	policy, err := r.find(ctx, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The filtering policy was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newFilteringPolicyModel(ctx, policy, types.BoolNull(), &resp.Diagnostics))...)
}

func (r *filteringPolicyResource) find(ctx context.Context, text string) (client.FilteringPolicy, error) {
	list, err := call[client.FilteringPolicyList](r.api.ListFilteringPolicies(ctx))
	if err != nil {
		return client.FilteringPolicy{}, err
	}
	return findByIDOrName(list.FilteringPolicies, "filtering policy", text, func(p client.FilteringPolicy) (id, name string) { return p.Id, p.Name })
}

func (m filteringPolicyModel) settings(ctx context.Context, diags *diag.Diagnostics) client.FilteringPolicySettings {
	block, allow := textsOf(ctx, m.Block, diags), textsOf(ctx, m.Allow, diags)
	answer := client.FilteringPolicySettingsBlockedAnswer(m.BlockedAnswer.ValueString())
	return client.FilteringPolicySettings{Name: m.Name.ValueString(), Block: &block, Allow: &allow, BlockedAnswer: &answer}
}

func newFilteringPolicyModel(ctx context.Context, p client.FilteringPolicy, takeover types.Bool, diags *diag.Diagnostics) filteringPolicyModel {
	return filteringPolicyModel{
		types.StringValue(p.Id), types.StringValue(p.Name), newTexts(ctx, p.Block, diags), newTexts(ctx, p.Allow, diags),
		types.StringPointerValue((*string)(p.BlockedAnswer)), takeover,
	}
}
