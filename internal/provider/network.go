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

type networkResource struct {
	namedResource[networkModel, client.NetworkSettings, client.Network, client.NetworkList]
}

func newNetworkResource() resource.Resource {
	return &networkResource{named[networkModel](namedAPI[client.NetworkSettings, client.Network, client.NetworkList]{
		kind:     "network",
		create:   (*client.Client).CreateNetwork,
		replace:  (*client.Client).ReplaceNetwork,
		get:      (*client.Client).GetNetwork,
		delete:   (*client.Client).DeleteNetwork,
		takeOver: (*client.Client).TakeOverNetwork,
		list:     (*client.Client).ListNetworks,
		items:    func(l client.NetworkList) []client.Network { return l.Networks },
		keys:     func(o client.Network) (id, name string) { return o.Id, o.Name },
	})}
}

type networkModel struct {
	ID           types.String `tfsdk:"id"`
	Name         types.String `tfsdk:"name"`
	AddressRange types.String `tfsdk:"address_range"`
	Takeover     types.Bool   `tfsdk:"takeover"`
}

func (r *networkResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_network"
}

func (r *networkResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A named address range, such as one VLAN's subnet. It cannot be deleted while a client group has it.",
		Attributes: map[string]schema.Attribute{
			"id":            idAttribute("The network's ID in Cadastre, which never changes."),
			"name":          schema.StringAttribute{Required: true, Description: "What people call the network: letters, digits, dots, hyphens and underscores."},
			"address_range": schema.StringAttribute{Required: true, Description: "The network's addresses, such as 192.0.2.0/24 or 2001:db8::/64."},
			"takeover":      takeoverAttribute(),
		},
	}
}

func (r *networkResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config networkModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, networks.Network{Name: config.Name.ValueString(), AddressRange: config.AddressRange.ValueString()}.Check())
}

func (m networkModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m networkModel) settings(context.Context, *diag.Diagnostics) client.NetworkSettings {
	return client.NetworkSettings{Name: m.Name.ValueString(), AddressRange: m.AddressRange.ValueString()}
}

func (m networkModel) showing(_ context.Context, n client.Network, _ *diag.Diagnostics) networkModel {
	return networkModel{types.StringValue(n.Id), types.StringValue(n.Name), types.StringValue(n.AddressRange), m.Takeover}
}
