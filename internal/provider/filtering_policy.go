package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

type filteringPolicyResource struct {
	namedResource[filteringPolicyModel, client.FilteringPolicySettings, client.FilteringPolicy, client.FilteringPolicyList]
}

func newFilteringPolicyResource() resource.Resource {
	return &filteringPolicyResource{named[filteringPolicyModel](namedAPI[client.FilteringPolicySettings, client.FilteringPolicy, client.FilteringPolicyList]{
		kind:     "filtering policy",
		create:   (*client.Client).CreateFilteringPolicy,
		replace:  (*client.Client).ReplaceFilteringPolicy,
		get:      (*client.Client).GetFilteringPolicy,
		delete:   (*client.Client).DeleteFilteringPolicy,
		takeOver: (*client.Client).TakeOverFilteringPolicy,
		list:     (*client.Client).ListFilteringPolicies,
		items:    func(l client.FilteringPolicyList) []client.FilteringPolicy { return l.FilteringPolicies },
		keys:     func(o client.FilteringPolicy) (id, name string) { return o.Id, o.Name },
	})}
}

type filteringPolicyModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Block         types.Set    `tfsdk:"block"`
	Allow         types.Set    `tfsdk:"allow"`
	BlockedAnswer types.String `tfsdk:"blocked_answer"`
	BlocklistIDs  types.Set    `tfsdk:"blocklist_ids"`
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
			"blocklist_ids": textsAttribute("The IDs of the blocklists whose domains to block. An allow entry wins over them."),
			"takeover":      takeoverAttribute(),
		},
	}
}

// ValidateConfig checks the entries even while the IDs of the blocklists are not
// known, which they never are when OpenTofu validates.
func (r *filteringPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config filteringPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Name.IsUnknown() || config.BlockedAnswer.IsUnknown() || !isKnown(ctx, config.Block) || !isKnown(ctx, config.Allow) {
		return
	}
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
	if isKnown(ctx, config.BlocklistIDs) {
		wanted.BlocklistIDs = textsOf(ctx, config.BlocklistIDs, &resp.Diagnostics)
	}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (m filteringPolicyModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m filteringPolicyModel) settings(ctx context.Context, diags *diag.Diagnostics) client.FilteringPolicySettings {
	block, allow, lists := textsOf(ctx, m.Block, diags), textsOf(ctx, m.Allow, diags), textsOf(ctx, m.BlocklistIDs, diags)
	answer := client.FilteringPolicySettingsBlockedAnswer(m.BlockedAnswer.ValueString())
	return client.FilteringPolicySettings{Name: m.Name.ValueString(), Block: &block, Allow: &allow, BlockedAnswer: &answer, BlocklistIds: &lists}
}

func (m filteringPolicyModel) showing(ctx context.Context, p client.FilteringPolicy, diags *diag.Diagnostics) filteringPolicyModel {
	return filteringPolicyModel{
		types.StringValue(p.Id), types.StringValue(p.Name), newTexts(ctx, p.Block, diags), newTexts(ctx, p.Allow, diags),
		types.StringPointerValue((*string)(p.BlockedAnswer)), newTexts(ctx, p.BlocklistIds, diags), m.Takeover,
	}
}
