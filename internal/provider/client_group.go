package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

type clientGroupResource struct{ configured }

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

func (r *clientGroupResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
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
	wanted := filtering.ClientGroup{Name: config.Name.ValueString(), AddressRanges: textsOf(ctx, config.AddressRanges, &resp.Diagnostics)}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (r *clientGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan clientGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	group, err := call[client.ClientGroup](r.api.CreateClientGroup(ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, "The client group was not created", hintedImport(err, func() error {
			_, err := r.find(ctx, wanted.Name)
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientGroupModel(ctx, group, plan.Takeover, &resp.Diagnostics))...)
}

func (r *clientGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state clientGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	group, err := call[client.ClientGroup](r.api.GetClientGroup(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The client group was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientGroupModel(ctx, group, state.Takeover, &resp.Diagnostics))...)
}

func (r *clientGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan clientGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	group, err := changeOwned[client.ClientGroup](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceClientGroup(ctx, plan.ID.ValueString(), wanted)
	})
	if err != nil {
		report(&resp.Diagnostics, "The client group was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientGroupModel(ctx, group, plan.Takeover, &resp.Diagnostics))...)
}

func (r *clientGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state clientGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteClientGroup(ctx, state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The client group was not deleted", err)
	}
}

func (r *clientGroupResource) takeOver(ctx context.Context, m clientGroupModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverClientGroup(ctx, m.ID.ValueString()) }
}

func (r *clientGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	group, err := r.find(ctx, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The client group was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientGroupModel(ctx, group, types.BoolNull(), &resp.Diagnostics))...)
}

func (r *clientGroupResource) find(ctx context.Context, text string) (client.ClientGroup, error) {
	list, err := call[client.ClientGroupList](r.api.ListClientGroups(ctx))
	if err != nil {
		return client.ClientGroup{}, err
	}
	return findByIDOrName(list.ClientGroups, "client group", text, func(g client.ClientGroup) (id, name string) { return g.Id, g.Name })
}

func (m clientGroupModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ClientGroupSettings {
	networks, ranges := textsOf(ctx, m.NetworkIDs, diags), textsOf(ctx, m.AddressRanges, diags)
	return client.ClientGroupSettings{
		Name: m.Name.ValueString(), NetworkIds: &networks, AddressRanges: &ranges, FilteringPolicyId: m.FilteringPolicyID.ValueStringPointer(),
	}
}

func newClientGroupModel(ctx context.Context, g client.ClientGroup, takeover types.Bool, diags *diag.Diagnostics) clientGroupModel {
	return clientGroupModel{
		types.StringValue(g.Id), types.StringValue(g.Name), newTexts(ctx, g.NetworkIds, diags), newTexts(ctx, g.AddressRanges, diags),
		types.StringPointerValue(g.FilteringPolicyId), takeover,
	}
}
