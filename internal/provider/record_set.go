package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/zones"
)

type recordSetResource struct{ configured }

type recordSetModel struct {
	ID     types.String `tfsdk:"id"`
	ZoneID types.String `tfsdk:"zone_id"`
	Name   types.String `tfsdk:"name"`
	Type   types.String `tfsdk:"type"`
	TTL    types.Int32  `tfsdk:"ttl"`
	Values types.Set    `tfsdk:"values"`
}

type recordSetResourceModel struct {
	recordSetModel
	Takeover types.Bool `tfsdk:"takeover"`
}

type recordSetDataModel struct {
	recordSetModel
	Owner types.Object `tfsdk:"owner"`
}

const (
	recordSetIDText = "The record set's ID in Cadastre, which never changes."
	recordZoneText  = "The ID of the zone that holds the record set."
	recordNameText  = "The full name, in the zone. The trailing dot is optional. A first label of * makes a wildcard."
	recordTypeText  = "The record type, such as A."
	recordTTLText   = "Seconds for which clients may remember the values."
	valuesText      = "Each value in zone-file syntax, such as \"10 mail.home.example.\" for MX. Names in it must be full, with the trailing dot. TXT strings must be in double quotes. Their order has no meaning."
)

func (r *recordSetResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_record_set"
}

func (r *recordSetResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "All the values of one name and record type in one zone.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   recordSetIDText,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"zone_id":  schema.StringAttribute{Required: true, Description: recordZoneText, PlanModifiers: replace},
			"name":     schema.StringAttribute{Required: true, Description: recordNameText, PlanModifiers: []planmodifier.String{replaceIfOtherName()}},
			"type":     schema.StringAttribute{Required: true, Description: recordTypeText, PlanModifiers: replace},
			"ttl":      schema.Int32Attribute{Required: true, Description: recordTTLText},
			"values":   schema.SetAttribute{Required: true, ElementType: types.StringType, Description: valuesText},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *recordSetResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

// ValidateConfig finds mistakes before a replacement deletes the old record
// set. The zone is often not known yet, and these checks do not need it.
func (r *recordSetResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config recordSetResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	values, err := config.Values.ToTerraformValue(ctx)
	if err != nil {
		resp.Diagnostics.AddError(invalidConfiguration, err.Error())
	}
	if resp.Diagnostics.HasError() || config.Name.IsUnknown() || config.Type.IsUnknown() || config.TTL.IsUnknown() || !values.IsFullyKnown() {
		return
	}
	settings := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	wanted := zones.RecordSet{
		Name: settings.Name, Type: string(settings.Type), Values: settings.Values,
		TTL: checkSeconds(&resp.Diagnostics, "ttl", config.TTL),
	}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

func (r *recordSetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan recordSetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	settings := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	const summary = "The record set was not created"
	set, err := call[client.RecordSet](r.api.CreateRecordSet(ctx, plan.ZoneID.ValueString(), settings))
	if isMissing(err) {
		resp.Diagnostics.AddAttributeError(path.Root("zone_id"), summary, err.Error())
		return
	}
	if err != nil {
		report(&resp.Diagnostics, summary, hintedImport(err, func() error {
			_, err := findRecordSet(ctx, r.api, plan.ZoneID.ValueString(), settings.Name, string(settings.Type))
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, recordSetResourceModel{newRecordSetModel(ctx, set, &resp.Diagnostics), plan.Takeover})...)
}

func (r *recordSetResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state recordSetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	set, err := call[client.RecordSet](r.api.GetRecordSet(ctx, state.ZoneID.ValueString(), state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The record set was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, recordSetResourceModel{newRecordSetModel(ctx, set, &resp.Diagnostics), state.Takeover})...)
}

func (r *recordSetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan recordSetResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	settings := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	const summary = "The record set was not changed"
	if err := r.takeOver(ctx, plan); err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	set, err := call[client.RecordSet](r.api.ReplaceRecordSet(ctx, plan.ZoneID.ValueString(), plan.ID.ValueString(), settings))
	if err != nil {
		report(&resp.Diagnostics, summary, hinted(err, takeoverHint))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, recordSetResourceModel{newRecordSetModel(ctx, set, &resp.Diagnostics), plan.Takeover})...)
}

func (r *recordSetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state recordSetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.takeOver(ctx, state)
	if err == nil {
		_, err = read(r.api.DeleteRecordSet(ctx, state.ZoneID.ValueString(), state.ID.ValueString()))
	}
	if err != nil && !isMissing(err) {
		report(&resp.Diagnostics, "The record set was not deleted", hinted(err, takeoverHint))
	}
}

func (r *recordSetResource) takeOver(ctx context.Context, m recordSetResourceModel) error {
	return takeOver(m.Takeover, func() (*http.Response, error) {
		return r.api.TakeOverRecordSet(ctx, m.ZoneID.ValueString(), m.ID.ValueString())
	})
}

func (m recordSetModel) settings(ctx context.Context, diags *diag.Diagnostics) client.RecordSetSettings {
	settings := client.RecordSetSettings{
		Name: m.Name.ValueString(),
		Type: client.RecordSetSettingsType(m.Type.ValueString()),
		Ttl:  m.TTL.ValueInt32(),
	}
	diags.Append(m.Values.ElementsAs(ctx, &settings.Values, false)...)
	return settings
}

func newRecordSetModel(ctx context.Context, set client.RecordSet, diags *diag.Diagnostics) recordSetModel {
	values, problems := types.SetValueFrom(ctx, types.StringType, set.Values)
	diags.Append(problems...)
	return recordSetModel{
		ID:     types.StringValue(set.Id),
		ZoneID: types.StringValue(set.ZoneId),
		Name:   types.StringValue(set.Name),
		Type:   types.StringValue(string(set.Type)),
		TTL:    types.Int32Value(set.Ttl),
		Values: values,
	}
}

// ImportState separates the parts of the ID with spaces, because a name can
// have a slash or a comma. A space in a name is written \032.
func (r *recordSetResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	set, err := r.findImport(ctx, strings.Fields(req.ID))
	if err != nil {
		report(&resp.Diagnostics, "The record set was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, recordSetResourceModel{recordSetModel: newRecordSetModel(ctx, set, &resp.Diagnostics)})...)
}

func (r *recordSetResource) findImport(ctx context.Context, parts []string) (client.RecordSet, error) {
	if len(parts) != 2 && len(parts) != 3 {
		return client.RecordSet{}, errors.New(`expected ZONE NAME TYPE, such as "home.example www.home.example A", or ZONE ID. Write a space in a name as \032.`)
	}
	zone, err := findZoneByIDOrName(ctx, r.api, parts[0])
	if err != nil {
		return client.RecordSet{}, err
	}
	if len(parts) == 2 {
		return call[client.RecordSet](r.api.GetRecordSet(ctx, zone.Id, parts[1]))
	}
	return findRecordSet(ctx, r.api, zone.Id, parts[1], parts[2])
}
