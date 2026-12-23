package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

type networkResource struct{ configured }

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

func (r *networkResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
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
	reportInvalid(&resp.Diagnostics, filtering.Network{Name: config.Name.ValueString(), AddressRange: config.AddressRange.ValueString()}.Check())
}

func (r *networkResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan networkModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	network, err := call[client.Network](r.api.CreateNetwork(ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The network was not created", hintedImport(err, func() error {
			_, err := r.find(ctx, plan.Name.ValueString())
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newNetworkModel(network, plan.Takeover))...)
}

func (r *networkResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state networkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	network, err := call[client.Network](r.api.GetNetwork(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The network was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newNetworkModel(network, state.Takeover))...)
}

func (r *networkResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan networkModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	network, err := changeOwned[client.Network](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceNetwork(ctx, plan.ID.ValueString(), plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, "The network was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newNetworkModel(network, plan.Takeover))...)
}

func (r *networkResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state networkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteNetwork(ctx, state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The network was not deleted", err)
	}
}

func (r *networkResource) takeOver(ctx context.Context, m networkModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverNetwork(ctx, m.ID.ValueString()) }
}

func (r *networkResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	network, err := r.find(ctx, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The network was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newNetworkModel(network, types.BoolNull()))...)
}

func (r *networkResource) find(ctx context.Context, text string) (client.Network, error) {
	list, err := call[client.NetworkList](r.api.ListNetworks(ctx))
	if err != nil {
		return client.Network{}, err
	}
	return findByIDOrName(list.Networks, "network", text, func(n client.Network) (id, name string) { return n.Id, n.Name })
}

func (m networkModel) settings() client.NetworkSettings {
	return client.NetworkSettings{Name: m.Name.ValueString(), AddressRange: m.AddressRange.ValueString()}
}

func newNetworkModel(n client.Network, takeover types.Bool) networkModel {
	return networkModel{types.StringValue(n.Id), types.StringValue(n.Name), types.StringValue(n.AddressRange), takeover}
}
