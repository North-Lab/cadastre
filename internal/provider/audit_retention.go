package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const auditRetentionID = string(client.AuditRetentionIdAuditRetention)

type auditRetentionResource struct {
	settingResource[auditRetentionModel, client.AuditRetentionSettings, client.AuditRetention]
}

func newAuditRetentionResource() resource.Resource {
	return &auditRetentionResource{setting[auditRetentionModel](settingAPI[client.AuditRetentionSettings]{
		id: auditRetentionID, subject: "Audit retention", defaults: "its defaults",
		create: (*client.Client).CreateAuditRetention, replace: (*client.Client).ReplaceAuditRetention,
		get: (*client.Client).GetAuditRetention, reset: (*client.Client).ResetAuditRetention, takeOver: (*client.Client).TakeOverAuditRetention,
	})}
}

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

func (m auditRetentionModel) wantsTakeover() types.Bool { return m.Takeover }

func (m auditRetentionModel) settings() client.AuditRetentionSettings {
	return client.AuditRetentionSettings{MaxAgeDays: m.MaxAgeDays.ValueInt32(), MaxSizeMib: m.MaxSizeMiB.ValueInt32()}
}

func (m auditRetentionModel) showing(r client.AuditRetention) auditRetentionModel {
	return auditRetentionModel{
		types.StringValue(string(r.Id)), types.Int32Value(r.MaxAgeDays), types.Int32Value(r.MaxSizeMib), m.Takeover,
	}
}
