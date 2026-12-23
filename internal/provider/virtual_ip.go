package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/virtualips"
)

const defaultTakeBackAfter = 300

type virtualIPResource struct {
	namedResource[virtualIPModel, client.VirtualIPSettings, client.VirtualIP, client.VirtualIPList]
}

func newVirtualIPResource() resource.Resource {
	return &virtualIPResource{named[virtualIPModel](namedAPI[client.VirtualIPSettings, client.VirtualIP, client.VirtualIPList]{
		kind:     "virtual IP",
		create:   (*client.Client).CreateVirtualIp,
		replace:  (*client.Client).ReplaceVirtualIp,
		get:      (*client.Client).GetVirtualIp,
		delete:   (*client.Client).DeleteVirtualIp,
		takeOver: (*client.Client).TakeOverVirtualIp,
		list:     (*client.Client).ListVirtualIps,
		items:    func(l client.VirtualIPList) []client.VirtualIP { return l.VirtualIps },
		keys:     func(o client.VirtualIP) (id, name string) { return o.Id, o.Name },
	})}
}

type virtualIPModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	Address         types.String `tfsdk:"address"`
	VirtualRouterID types.Int64  `tfsdk:"virtual_router_id"`
	NodeAddresses   types.Set    `tfsdk:"node_addresses"`
	PreferredNodes  types.List   `tfsdk:"preferred_nodes"`
	TakeBackAfter   types.Int64  `tfsdk:"take_back_after"`
	Takeover        types.Bool   `tfsdk:"takeover"`
}

func (r *virtualIPResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_virtual_ip"
}

func (r *virtualIPResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An address that clients use for DNS, which moves to another node when its holder stops answering. Each node needs virtual_ip.interface in its bootstrap file to take part.",
		Attributes: map[string]schema.Attribute{
			"id":                idAttribute("The virtual IP's ID in Cadastre, which never changes."),
			"name":              schema.StringAttribute{Required: true, Description: "What people call the virtual IP: letters, digits, dots, hyphens and underscores."},
			"address":           schema.StringAttribute{Required: true, Description: "The IPv4 or IPv6 address, such as 192.0.2.53. No machine may have it as an address of its own."},
			"virtual_router_id": schema.Int64Attribute{Required: true, Description: "A number from 1 to 255 that nothing else on the network segment uses for VRRP. An IPv4 and an IPv6 address can have the same one."},
			"node_addresses":    textsAttribute("The own address of every node, for a network that does not carry multicast. Without any, the nodes find each other by multicast."),
			"preferred_nodes": schema.ListAttribute{
				Optional: true, Computed: true, ElementType: types.StringType,
				Default:     listdefault.StaticValue(types.ListValueMust(types.StringType, []attr.Value{})),
				Description: "The IDs of the nodes that should hold the address, the most preferred first. Without any, it stays where it is until its holder stops.",
			},
			"take_back_after": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(defaultTakeBackAfter),
				Description: "How many seconds, from 1 to 86400, a more preferred node must have worked without a fault before it takes the address from another one that works. It is 300 by default.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *virtualIPResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config virtualIPModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	takeBackAfter := defaultTakeBackAfter
	if !config.TakeBackAfter.IsNull() {
		takeBackAfter = int(config.TakeBackAfter.ValueInt64())
	}
	wanted := virtualips.VirtualIP{
		Name: config.Name.ValueString(), Address: config.Address.ValueString(), RouterID: int(config.VirtualRouterID.ValueInt64()),
		NodeAddresses: textsOf(ctx, config.NodeAddresses, &resp.Diagnostics), PreferredNodes: config.preferredNodes(ctx, &resp.Diagnostics), TakeBackAfter: takeBackAfter,
	}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (m virtualIPModel) preferredNodes(ctx context.Context, diags *diag.Diagnostics) []string {
	nodes := []string{}
	if !m.PreferredNodes.IsNull() {
		diags.Append(m.PreferredNodes.ElementsAs(ctx, &nodes, false)...)
	}
	return nodes
}

func (m virtualIPModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m virtualIPModel) settings(ctx context.Context, diags *diag.Diagnostics) client.VirtualIPSettings {
	nodeAddresses, preferred := textsOf(ctx, m.NodeAddresses, diags), m.preferredNodes(ctx, diags)
	return client.VirtualIPSettings{
		Name: m.Name.ValueString(), Address: m.Address.ValueString(), VirtualRouterId: m.VirtualRouterID.ValueInt64(),
		NodeAddresses: &nodeAddresses, PreferredNodes: &preferred, TakeBackAfter: m.TakeBackAfter.ValueInt64Pointer(),
	}
}

func (m virtualIPModel) showing(ctx context.Context, v client.VirtualIP, diags *diag.Diagnostics) virtualIPModel {
	preferred := []string{}
	if v.PreferredNodes != nil {
		preferred = *v.PreferredNodes
	}
	nodes, problems := types.ListValueFrom(ctx, types.StringType, preferred)
	diags.Append(problems...)
	return virtualIPModel{
		types.StringValue(v.Id), types.StringValue(v.Name), types.StringValue(v.Address), types.Int64Value(v.VirtualRouterId),
		newTexts(ctx, v.NodeAddresses, diags), nodes, types.Int64PointerValue(v.TakeBackAfter), m.Takeover,
	}
}
