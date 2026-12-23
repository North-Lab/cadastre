package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/identity"
)

const identityProviderID = string(client.IdentityProviderIdIdentityProvider)

type identityProviderResource struct{ configured }

type identityProviderModel struct {
	ID             types.String `tfsdk:"id"`
	Issuer         types.String `tfsdk:"issuer"`
	ClientID       types.String `tfsdk:"client_id"`
	AdminGroups    types.Set    `tfsdk:"admin_groups"`
	ReadOnlyGroups types.Set    `tfsdk:"read_only_groups"`
	Takeover       types.Bool   `tfsdk:"takeover"`
}

func (r *identityProviderResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_identity_provider"
}

func (r *identityProviderResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	groups := func(description string) schema.SetAttribute {
		return schema.SetAttribute{
			Optional: true, Computed: true, ElementType: types.StringType, Description: description,
			Default: setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
		}
	}
	resp.Schema = schema.Schema{
		Description: "The identity provider that people log in with. There is only one, and deleting it ends every session.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Always " + identityProviderID + ".",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"issuer":           schema.StringAttribute{Required: true, Description: "The provider's issuer, exactly as its discovery document writes it. Another issuer ends every session."},
			"client_id":        schema.StringAttribute{Required: true, Description: "The ID of Cadastre's client at the provider: a public one that may use the device-code flow. Another client ends every session."},
			"admin_groups":     groups("The provider's groups whose members can do everything. This role wins for someone who has both."),
			"read_only_groups": groups("The provider's groups whose members can change nothing."),
			"takeover":         takeoverAttribute(),
		},
	}
}

func (r *identityProviderResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *identityProviderResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config identityProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	wanted := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, identity.Provider{
		Issuer: wanted.Issuer, ClientID: wanted.ClientId, AdminGroups: *wanted.AdminGroups, ReadOnlyGroups: *wanted.ReadOnlyGroups,
	}.Check())
}

func (r *identityProviderResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan identityProviderModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	created, err := call[client.IdentityProvider](r.api.CreateIdentityProvider(ctx, wanted))
	if isConflict(err) {
		err = fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, identityProviderID)
	}
	if err != nil {
		report(&resp.Diagnostics, "The identity provider was not set", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newIdentityProviderModel(ctx, created, plan.Takeover, &resp.Diagnostics))...)
}

func (r *identityProviderResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state identityProviderModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := call[client.IdentityProvider](r.api.GetIdentityProvider(ctx))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The identity provider was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newIdentityProviderModel(ctx, found, state.Takeover, &resp.Diagnostics))...)
}

func (r *identityProviderResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan identityProviderModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	replaced, err := changeOwned[client.IdentityProvider](plan.Takeover, r.takeOver(ctx), func() (*http.Response, error) {
		return r.api.ReplaceIdentityProvider(ctx, wanted)
	})
	if err != nil {
		report(&resp.Diagnostics, "The identity provider was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newIdentityProviderModel(ctx, replaced, plan.Takeover, &resp.Diagnostics))...)
}

func (r *identityProviderResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state identityProviderModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx), func() (*http.Response, error) { return r.api.DeleteIdentityProvider(ctx) })
	if err != nil {
		report(&resp.Diagnostics, "The identity provider was not removed", err)
	}
}

func (r *identityProviderResource) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.api.TakeOverIdentityProvider(ctx) }
}

func (r *identityProviderResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "The identity provider was not imported"
	if req.ID != identityProviderID {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is only one, with the ID %s, not %q", identityProviderID, req.ID))
		return
	}
	found, err := call[client.IdentityProvider](r.api.GetIdentityProvider(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newIdentityProviderModel(ctx, found, types.BoolNull(), &resp.Diagnostics))...)
}

func (m identityProviderModel) settings(ctx context.Context, diags *diag.Diagnostics) client.IdentityProviderSettings {
	list := func(groups types.Set) *[]string {
		texts := []string{}
		if !groups.IsNull() {
			diags.Append(groups.ElementsAs(ctx, &texts, false)...)
		}
		return &texts
	}
	return client.IdentityProviderSettings{
		Issuer: m.Issuer.ValueString(), ClientId: m.ClientID.ValueString(),
		AdminGroups: list(m.AdminGroups), ReadOnlyGroups: list(m.ReadOnlyGroups),
	}
}

func newIdentityProviderModel(ctx context.Context, found client.IdentityProvider, takeover types.Bool, diags *diag.Diagnostics) identityProviderModel {
	set := func(groups *[]string) types.Set {
		if groups == nil {
			groups = &[]string{}
		}
		value, problems := types.SetValueFrom(ctx, types.StringType, *groups)
		diags.Append(problems...)
		return value
	}
	return identityProviderModel{
		ID: types.StringValue(string(found.Id)), Issuer: types.StringValue(found.Issuer), ClientID: types.StringValue(found.ClientId),
		AdminGroups: set(found.AdminGroups), ReadOnlyGroups: set(found.ReadOnlyGroups), Takeover: takeover,
	}
}
