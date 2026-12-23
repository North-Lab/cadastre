package provider

import (
	"context"
	"errors"
	"fmt"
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

const clientAccessID = string(client.ClientAccessIdClientAccess)

// clientAccessResource is the one setting for which clients may ask. It always
// exists, so creating it means changing the defaults, and deleting it means
// going back to them.
type clientAccessResource struct{ configured }

type clientAccessModel struct {
	ID            types.String `tfsdk:"id"`
	AllowedRanges types.Set    `tfsdk:"allowed_ranges"`
}

func (r *clientAccessResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_client_access"
}

func (r *clientAccessResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Which clients may ask. There is only one, and deleting it brings back the defaults: private, loopback, link-local and Tailscale addresses.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Always " + clientAccessID + ".",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"allowed_ranges": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "Address ranges, such as 192.0.2.0/24 or 2001:db8::/32. They replace the defaults. A client outside all of them is refused, for local zones too.",
			},
		},
	}
}

func (r *clientAccessResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *clientAccessResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config clientAccessModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	wanted := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.ClientAccess{AllowedRanges: wanted.AllowedRanges}.Check())
}

// Create refuses to replace ranges that something else set, as creating any
// other object that exists is refused (ADR 0006).
func (r *clientAccessResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	const summary = "Client access was not created"
	existing, err := call[client.ClientAccess](r.api.GetClientAccess(ctx))
	if err == nil && !slices.Equal(existing.AllowedRanges, settings.DefaultAllowedRanges()) {
		err = errors.New("the allowed ranges are no longer the defaults; import " + clientAccessID + " if nothing else manages them, or add a moved block if this block has a new name")
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	var plan clientAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if replaced, ok := r.replace(ctx, plan, summary, &resp.Diagnostics); ok {
		resp.Diagnostics.Append(resp.State.Set(ctx, replaced)...)
	}
}

func (r *clientAccessResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan clientAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if replaced, ok := r.replace(ctx, plan, "Client access was not changed", &resp.Diagnostics); ok {
		resp.Diagnostics.Append(resp.State.Set(ctx, replaced)...)
	}
}

func (r *clientAccessResource) replace(ctx context.Context, plan clientAccessModel, summary string, diags *diag.Diagnostics) (clientAccessModel, bool) {
	wanted := plan.settings(ctx, diags)
	if diags.HasError() {
		return clientAccessModel{}, false
	}
	replaced, err := call[client.ClientAccess](r.api.ReplaceClientAccess(ctx, wanted))
	if err != nil {
		report(diags, summary, err)
		return clientAccessModel{}, false
	}
	return newClientAccessModel(ctx, replaced, diags), true
}

func (r *clientAccessResource) Read(ctx context.Context, _ resource.ReadRequest, resp *resource.ReadResponse) {
	access, err := call[client.ClientAccess](r.api.GetClientAccess(ctx))
	if err != nil {
		report(&resp.Diagnostics, "Client access was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, &resp.Diagnostics))...)
}

func (r *clientAccessResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	if _, err := read(r.api.ResetClientAccess(ctx)); err != nil {
		report(&resp.Diagnostics, "Client access was not reset to its defaults", err)
	}
}

func (r *clientAccessResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "Client access was not imported"
	if req.ID != clientAccessID {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is only one, with the ID %s, not %q", clientAccessID, req.ID))
		return
	}
	access, err := call[client.ClientAccess](r.api.GetClientAccess(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, &resp.Diagnostics))...)
}

func (m clientAccessModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ClientAccessSettings {
	var wanted client.ClientAccessSettings
	diags.Append(m.AllowedRanges.ElementsAs(ctx, &wanted.AllowedRanges, false)...)
	return wanted
}

func newClientAccessModel(ctx context.Context, access client.ClientAccess, diags *diag.Diagnostics) clientAccessModel {
	ranges, problems := types.SetValueFrom(ctx, types.StringType, access.AllowedRanges)
	diags.Append(problems...)
	return clientAccessModel{types.StringValue(string(access.Id)), ranges}
}
