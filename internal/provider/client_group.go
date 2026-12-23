package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/networks"
)

type clientGroupResource struct {
	namedResource[clientGroupModel, client.ClientGroupSettings, client.ClientGroup, client.ClientGroupList]
}

func newClientGroupResource() resource.Resource {
	return &clientGroupResource{named[clientGroupModel](namedAPI[client.ClientGroupSettings, client.ClientGroup, client.ClientGroupList]{
		kind:     "client group",
		create:   (*client.Client).CreateClientGroup,
		replace:  (*client.Client).ReplaceClientGroup,
		get:      (*client.Client).GetClientGroup,
		delete:   (*client.Client).DeleteClientGroup,
		takeOver: (*client.Client).TakeOverClientGroup,
		list:     (*client.Client).ListClientGroups,
		items:    func(l client.ClientGroupList) []client.ClientGroup { return l.ClientGroups },
		keys:     func(o client.ClientGroup) (id, name string) { return o.Id, o.Name },
	})}
}

type clientGroupModel struct {
	ID                types.String `tfsdk:"id"`
	Name              types.String `tfsdk:"name"`
	NetworkIDs        types.Set    `tfsdk:"network_ids"`
	AddressRanges     types.Set    `tfsdk:"address_ranges"`
	FilteringPolicyID types.String `tfsdk:"filtering_policy_id"`
	Takeover          types.Bool   `tfsdk:"takeover"`
}

func (r *clientGroupResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_client_group"
}

func (r *clientGroupResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A named set of clients that share a filtering policy. A client in several groups gets the one with the most specific address range.",
		Attributes: map[string]schema.Attribute{
			"id":                  idAttribute("The client group's ID in Cadastre, which never changes."),
			"name":                schema.StringAttribute{Required: true, Description: "What people call the client group: letters, digits, dots, hyphens and underscores."},
			"network_ids":         textsAttribute("The IDs of the networks whose clients are in the group."),
			"address_ranges":      textsAttribute("More address ranges whose clients are in the group, such as 192.0.2.7/32 for one device. No two groups can have the same range."),
			"filtering_policy_id": schema.StringAttribute{Optional: true, Description: "The ID of the group's filtering policy. Without one, nothing is filtered for the group, whatever the default filtering policy is."},
			"takeover":            takeoverAttribute(),
		},
	}
}

// ValidateConfig checks the ranges even while the IDs of the networks and the
// policy are not known, which they never are when OpenTofu validates.
func (r *clientGroupResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config clientGroupModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Name.IsUnknown() || !isKnown(ctx, config.AddressRanges) {
		return
	}
	if policy := config.FilteringPolicyID; !policy.IsUnknown() && !policy.IsNull() && policy.ValueString() == "" {
		addFault(&resp.Diagnostics, invalidConfiguration, "filtering_policy_id", "it is empty; leave it out to filter nothing for the group")
	}
	wanted := networks.ClientGroup{Name: config.Name.ValueString(), AddressRanges: textsOf(ctx, config.AddressRanges, &resp.Diagnostics)}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (m clientGroupModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m clientGroupModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ClientGroupSettings {
	networks, ranges := textsOf(ctx, m.NetworkIDs, diags), textsOf(ctx, m.AddressRanges, diags)
	return client.ClientGroupSettings{
		Name: m.Name.ValueString(), NetworkIds: &networks, AddressRanges: &ranges, FilteringPolicyId: m.FilteringPolicyID.ValueStringPointer(),
	}
}

func (m clientGroupModel) showing(ctx context.Context, g client.ClientGroup, diags *diag.Diagnostics) clientGroupModel {
	return clientGroupModel{
		types.StringValue(g.Id), types.StringValue(g.Name), newTexts(ctx, g.NetworkIds, diags), newTexts(ctx, g.AddressRanges, diags),
		types.StringPointerValue(g.FilteringPolicyId), m.Takeover,
	}
}
