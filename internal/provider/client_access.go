package provider

import (
	"context"
	"fmt"
	"net/http"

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
	Takeover      types.Bool   `tfsdk:"takeover"`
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
			"takeover": takeoverAttribute(),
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

// Create leaves it to the node to refuse when something else has set the ranges
// (ADR 0006), because two creations at once could both find the defaults here.
func (r *clientAccessResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	const summary = "Client access was not created"
	var plan clientAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	access, err := call[client.ClientAccess](r.api.CreateClientAccess(ctx, wanted))
	if isConflict(err) {
		err = fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, clientAccessID)
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, plan.Takeover, &resp.Diagnostics))...)
}

func (r *clientAccessResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan clientAccessModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	const summary = "Client access was not changed"
	if err := r.takeOver(ctx, plan); err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	access, err := call[client.ClientAccess](r.api.ReplaceClientAccess(ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, summary, hinted(err, takeoverHint))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, plan.Takeover, &resp.Diagnostics))...)
}

func (r *clientAccessResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state clientAccessModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	access, err := call[client.ClientAccess](r.api.GetClientAccess(ctx))
	if err != nil {
		report(&resp.Diagnostics, "Client access was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, state.Takeover, &resp.Diagnostics))...)
}

func (r *clientAccessResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state clientAccessModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.takeOver(ctx, state)
	if err == nil {
		_, err = read(r.api.ResetClientAccess(ctx))
	}
	if err != nil {
		report(&resp.Diagnostics, "Client access was not reset to its defaults", hinted(err, takeoverHint))
	}
}

// takeOver has nothing to do while the defaults apply, which belong to nobody.
func (r *clientAccessResource) takeOver(ctx context.Context, m clientAccessModel) error {
	err := takeOver(m.Takeover, func() (*http.Response, error) { return r.api.TakeOverClientAccess(ctx) })
	if isMissing(err) {
		return nil
	}
	return err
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
	resp.Diagnostics.Append(resp.State.Set(ctx, newClientAccessModel(ctx, access, types.BoolNull(), &resp.Diagnostics))...)
}

func (m clientAccessModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ClientAccessSettings {
	var wanted client.ClientAccessSettings
	diags.Append(m.AllowedRanges.ElementsAs(ctx, &wanted.AllowedRanges, false)...)
	return wanted
}

func newClientAccessModel(ctx context.Context, access client.ClientAccess, takeover types.Bool, diags *diag.Diagnostics) clientAccessModel {
	ranges, problems := types.SetValueFrom(ctx, types.StringType, access.AllowedRanges)
	diags.Append(problems...)
	return clientAccessModel{types.StringValue(string(access.Id)), ranges, takeover}
}
