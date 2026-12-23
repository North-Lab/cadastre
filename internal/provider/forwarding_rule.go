package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

type forwardingRuleResource struct{ configured }

type forwardingRuleModel struct {
	ID          types.String `tfsdk:"id"`
	Domain      types.String `tfsdk:"domain"`
	UpstreamIDs types.Set    `tfsdk:"upstream_ids"`
	Takeover    types.Bool   `tfsdk:"takeover"`
}

func (r *forwardingRuleResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_forwarding_rule"
}

func (r *forwardingRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Sends a domain and everything below it to certain upstreams, and to no others.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The rule's ID in Cadastre, which never changes.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"domain": schema.StringAttribute{Required: true, Description: "The domain, such as ts.net or 168.192.in-addr.arpa. A rule for a more specific domain wins."},
			"upstream_ids": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "The IDs of the upstreams to ask, which are asked in the order of their names. A plain upstream is asked even while there are encrypted ones.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *forwardingRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

// ValidateConfig checks the domain alone while the IDs are not known, as when
// the same apply creates the upstreams.
func (r *forwardingRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config forwardingRuleModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Domain.IsUnknown() {
		return
	}
	if !req.Config.Raw.IsFullyKnown() {
		reportInvalid(&resp.Diagnostics, settings.CheckRuleDomain(config.Domain.ValueString()))
		return
	}
	wanted := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.ForwardingRule{Domain: wanted.Domain, UpstreamIDs: wanted.UpstreamIds}.Check())
}

func (r *forwardingRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan forwardingRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	rule, err := call[client.ForwardingRule](r.api.CreateForwardingRule(ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, "The forwarding rule was not created", hintedImport(err, func() error {
			_, err := findForwardingRuleByIDOrDomain(ctx, r.api, wanted.Domain)
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newForwardingRuleModel(ctx, rule, plan.Takeover, &resp.Diagnostics))...)
}

func (r *forwardingRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state forwardingRuleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rule, err := call[client.ForwardingRule](r.api.GetForwardingRule(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The forwarding rule was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newForwardingRuleModel(ctx, rule, state.Takeover, &resp.Diagnostics))...)
}

func (r *forwardingRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan forwardingRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	rule, err := changeOwned[client.ForwardingRule](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceForwardingRule(ctx, plan.ID.ValueString(), wanted)
	})
	if err != nil {
		report(&resp.Diagnostics, "The forwarding rule was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newForwardingRuleModel(ctx, rule, plan.Takeover, &resp.Diagnostics))...)
}

func (r *forwardingRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state forwardingRuleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteForwardingRule(ctx, state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The forwarding rule was not deleted", err)
	}
}

func (r *forwardingRuleResource) takeOver(ctx context.Context, m forwardingRuleModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverForwardingRule(ctx, m.ID.ValueString()) }
}

func (r *forwardingRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	rule, err := findForwardingRuleByIDOrDomain(ctx, r.api, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The forwarding rule was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newForwardingRuleModel(ctx, rule, types.BoolNull(), &resp.Diagnostics))...)
}

func findForwardingRuleByIDOrDomain(ctx context.Context, api *client.Client, text string) (client.ForwardingRule, error) {
	list, err := call[client.ForwardingRuleList](api.ListForwardingRules(ctx))
	if err != nil {
		return client.ForwardingRule{}, err
	}
	i := slices.IndexFunc(list.ForwardingRules, func(r client.ForwardingRule) bool { return r.Id == text })
	if i < 0 {
		i = slices.IndexFunc(list.ForwardingRules, func(r client.ForwardingRule) bool { return sameName(r.Domain, text) })
	}
	if i < 0 {
		return client.ForwardingRule{}, fmt.Errorf("there is no forwarding rule with the domain or ID %q", text)
	}
	return list.ForwardingRules[i], nil
}

func (m forwardingRuleModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ForwardingRuleSettings {
	wanted := client.ForwardingRuleSettings{Domain: m.Domain.ValueString()}
	diags.Append(m.UpstreamIDs.ElementsAs(ctx, &wanted.UpstreamIds, false)...)
	return wanted
}

func newForwardingRuleModel(ctx context.Context, r client.ForwardingRule, takeover types.Bool, diags *diag.Diagnostics) forwardingRuleModel {
	upstreams, problems := types.SetValueFrom(ctx, types.StringType, r.UpstreamIds)
	diags.Append(problems...)
	return forwardingRuleModel{types.StringValue(r.Id), types.StringValue(r.Domain), upstreams, takeover}
}
