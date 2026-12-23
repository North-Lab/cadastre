package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const snapshotScheduleID = string(client.SnapshotScheduleIdSnapshotSchedule)

type snapshotScheduleResource struct {
	settingResource[snapshotScheduleModel, client.SnapshotScheduleSettings, client.SnapshotSchedule]
}

func newSnapshotScheduleResource() resource.Resource {
	return &snapshotScheduleResource{setting[snapshotScheduleModel](settingAPI[client.SnapshotScheduleSettings]{
		id: snapshotScheduleID, subject: "The snapshot schedule", defaults: "its defaults",
		create: (*client.Client).CreateSnapshotSchedule, replace: (*client.Client).ReplaceSnapshotSchedule,
		get: (*client.Client).GetSnapshotSchedule, reset: (*client.Client).ResetSnapshotSchedule, takeOver: (*client.Client).TakeOverSnapshotSchedule,
	})}
}

type snapshotScheduleModel struct {
	ID            types.String `tfsdk:"id"`
	IntervalHours types.Int32  `tfsdk:"interval_hours"`
	Keep          types.Int32  `tfsdk:"keep"`
	Takeover      types.Bool   `tfsdk:"takeover"`
}

func (r *snapshotScheduleResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_snapshot_schedule"
}

func (r *snapshotScheduleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "How often each node takes a snapshot, and how many it keeps. There is only one schedule, and deleting it brings back the defaults: every 24 hours, and 7 snapshots. A node takes none unless its bootstrap file has a snapshots.directory.",
		Attributes: map[string]schema.Attribute{
			"id": idAttribute("Always " + snapshotScheduleID + "."),
			"interval_hours": schema.Int32Attribute{
				Required:    true,
				Description: "Hours between two scheduled snapshots of a node, up to 8784. 0 turns them off.",
			},
			"keep": schema.Int32Attribute{
				Required:    true,
				Description: "How many scheduled snapshots each node keeps, from 1 to 1000. Requested ones are always kept.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *snapshotScheduleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config snapshotScheduleModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.SnapshotSchedule{
		IntervalHours: int(config.IntervalHours.ValueInt32()), Keep: int(config.Keep.ValueInt32()),
	}.Check())
}

func (m snapshotScheduleModel) wantsTakeover() types.Bool { return m.Takeover }

func (m snapshotScheduleModel) settings() client.SnapshotScheduleSettings {
	return client.SnapshotScheduleSettings{IntervalHours: m.IntervalHours.ValueInt32(), Keep: m.Keep.ValueInt32()}
}

func (m snapshotScheduleModel) showing(r client.SnapshotSchedule) snapshotScheduleModel {
	return snapshotScheduleModel{
		types.StringValue(string(r.Id)), types.Int32Value(r.IntervalHours), types.Int32Value(r.Keep), m.Takeover,
	}
}
