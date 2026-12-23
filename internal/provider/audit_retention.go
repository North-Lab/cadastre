package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const auditRetentionID = string(client.AuditRetentionIdAuditRetention)

// auditRetentionResource is the one setting for how much audit history is kept.
// It always exists, like client access.
type auditRetentionResource struct{ configured }

type auditRetentionModel struct {
	ID         types.String `tfsdk:"id"`
	MaxAgeDays types.Int32  `tfsdk:"max_age_days"`
	MaxSizeMiB types.Int32  `tfsdk:"max_size_mib"`
	Takeover   types.Bool   `tfsdk:"takeover"`
}

func (r *auditRetentionResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_audit_retention"
}

func (r *auditRetentionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "How much audit history the cluster keeps. There is only one, and deleting it brings back the defaults: 90 days and 32 MiB. The oldest entries are removed when either limit is reached.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Always " + auditRetentionID + ".",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"max_age_days": schema.Int32Attribute{
				Required:    true,
				Description: "Days after which an entry is removed, from 1 to 3650.",
			},
			"max_size_mib": schema.Int32Attribute{
				Required:    true,
				Description: "The most space that all entries together take, in MiB, from 1 to 256. Every node holds them in memory.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *auditRetentionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *auditRetentionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config auditRetentionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.AuditRetention{
		MaxAgeDays: int(config.MaxAgeDays.ValueInt32()), MaxSizeMiB: int(config.MaxSizeMiB.ValueInt32()),
	}.Check())
}

// Create leaves it to the node to refuse when something else has set the limits
// (ADR 0006), because two creations at once could both find the defaults here.
func (r *auditRetentionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	const summary = "Audit retention was not created"
	var plan auditRetentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	retention, err := call[client.AuditRetention](r.api.CreateAuditRetention(ctx, plan.settings()))
	if isConflict(err) {
		err = fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, auditRetentionID)
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newAuditRetentionModel(retention, plan.Takeover))...)
}

func (r *auditRetentionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan auditRetentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	retention, err := changeOwned[client.AuditRetention](plan.Takeover, r.takeOver(ctx), func() (*http.Response, error) {
		return r.api.ReplaceAuditRetention(ctx, plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, "Audit retention was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newAuditRetentionModel(retention, plan.Takeover))...)
}

func (r *auditRetentionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state auditRetentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	retention, err := call[client.AuditRetention](r.api.GetAuditRetention(ctx))
	if err != nil {
		report(&resp.Diagnostics, "Audit retention was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newAuditRetentionModel(retention, state.Takeover))...)
}

func (r *auditRetentionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state auditRetentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx), func() (*http.Response, error) { return r.api.ResetAuditRetention(ctx) })
	if err != nil {
		report(&resp.Diagnostics, "Audit retention was not reset to its defaults", err)
	}
}

func (r *auditRetentionResource) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.api.TakeOverAuditRetention(ctx) }
}

func (r *auditRetentionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "Audit retention was not imported"
	if req.ID != auditRetentionID {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is only one, with the ID %s, not %q", auditRetentionID, req.ID))
		return
	}
	retention, err := call[client.AuditRetention](r.api.GetAuditRetention(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newAuditRetentionModel(retention, types.BoolNull()))...)
}

func (m auditRetentionModel) settings() client.AuditRetentionSettings {
	return client.AuditRetentionSettings{MaxAgeDays: m.MaxAgeDays.ValueInt32(), MaxSizeMib: m.MaxSizeMiB.ValueInt32()}
}

func newAuditRetentionModel(retention client.AuditRetention, takeover types.Bool) auditRetentionModel {
	return auditRetentionModel{
		types.StringValue(string(retention.Id)), types.Int32Value(retention.MaxAgeDays), types.Int32Value(retention.MaxSizeMib), takeover,
	}
}
