package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

type recordSetResource struct{ configured }

type recordSetModel struct {
	ID     types.String `tfsdk:"id"`
	ZoneID types.String `tfsdk:"zone_id"`
	Name   types.String `tfsdk:"name"`
	Type   types.String `tfsdk:"type"`
	TTL    types.Int32  `tfsdk:"ttl"`
	Values types.Set    `tfsdk:"values"`

	ReverseRecords types.Bool `tfsdk:"reverse_records"`

	// Each typed field is another view of Values.
	A     types.Set    `tfsdk:"a"`
	AAAA  types.Set    `tfsdk:"aaaa"`
	CAA   types.Set    `tfsdk:"caa"`
	CNAME types.String `tfsdk:"cname"`
	MX    types.Set    `tfsdk:"mx"`
	SRV   types.Set    `tfsdk:"srv"`
	TXT   types.Set    `tfsdk:"txt"`
}

type recordSetResourceModel struct {
	recordSetModel
	Takeover types.Bool `tfsdk:"takeover"`
}

type recordSetDataModel struct {
	recordSetModel
	Owner            types.Object `tfsdk:"owner"`
	Generated        types.Bool   `tfsdk:"generated"`
	ReverseConflicts types.List   `tfsdk:"reverse_conflicts"`
}

const (
	recordSetIDText    = "The record set's ID in Cadastre, which never changes."
	recordZoneText     = "The ID of the zone that holds the record set."
	recordNameText     = "The full name, in the zone. The trailing dot is optional. A first label of * makes a wildcard."
	recordTypeText     = "The record type, such as A."
	recordTTLText      = "Seconds for which clients may remember the values."
	valuesText         = "Each value in zone-file syntax, such as \"10 mail.home.example.\" for MX. Names in it must be full, with the trailing dot. TXT strings must be in double quotes. Their order has no meaning."
	reverseRecordsText = "Whether Cadastre generates a PTR record for each address, as long as a zone for it exists. Only for A and AAAA, and not for a wildcard."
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
			"zone_id":         schema.StringAttribute{Required: true, Description: recordZoneText, PlanModifiers: replace},
			"name":            schema.StringAttribute{Required: true, Description: recordNameText, PlanModifiers: []planmodifier.String{replaceIfOtherName()}},
			"type":            schema.StringAttribute{Optional: true, Computed: true, Description: recordTypeText + " Needed with values. Another type replaces the record set."},
			"ttl":             schema.Int32Attribute{Required: true, Description: recordTTLText},
			"values":          schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, Description: valuesText + " Use this for types that have no field of their own."},
			"reverse_records": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: reverseRecordsText + " The default is false."},
			"takeover":        takeoverAttribute(),
		},
	}
	for _, f := range typedFields {
		resp.Schema.Attributes[f.name] = f.attribute()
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
	if resp.Diagnostics.HasError() {
		return
	}
	config.checkForm(ctx, &resp.Diagnostics)
	wanted, known := config.written(ctx)
	if resp.Diagnostics.HasError() || !known || config.Name.IsUnknown() || config.TTL.IsUnknown() {
		return
	}
	var problems diag.Diagnostics
	wanted.Name = config.Name.ValueString()
	wanted.TTL = checkSeconds(&problems, "ttl", config.TTL)
	wanted.ReverseRecords = config.ReverseRecords.ValueBool()
	reportInvalid(&problems, wanted.Check())
	resp.Diagnostics.Append(config.atField(problems)...)
}

func (r *recordSetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var config, plan recordSetResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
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
		config.reportAtField(&resp.Diagnostics, summary, hintedImport(err, func() error {
			_, err := findRecordSet(ctx, r.api, plan.ZoneID.ValueString(), settings.Name, settings.Type)
			return err
		}))
		return
	}
	keepRecordSet(ctx, &resp.State, set, plan, &resp.Diagnostics)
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
	keepRecordSet(ctx, &resp.State, set, state, &resp.Diagnostics)
}

func (r *recordSetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var config, plan recordSetResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	settings := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	set, err := changeOwned[client.RecordSet](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceRecordSet(ctx, plan.ZoneID.ValueString(), plan.ID.ValueString(), settings)
	})
	if err != nil {
		config.reportAtField(&resp.Diagnostics, "The record set was not changed", err)
		return
	}
	keepRecordSet(ctx, &resp.State, set, plan, &resp.Diagnostics)
}

// keepRecordSet puts what the API answered in the state, in the spelling of the
// earlier plan or state.
func keepRecordSet(ctx context.Context, state *tfsdk.State, set client.RecordSet, earlier recordSetResourceModel, diags *diag.Diagnostics) {
	model := newRecordSetModel(ctx, set, diags)
	model.keepSpelling(earlier.recordSetModel)
	diags.Append(state.Set(ctx, recordSetResourceModel{model, earlier.Takeover})...)
	warnOfConflicts(set, diags)
}

func (r *recordSetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state recordSetResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteRecordSet(ctx, state.ZoneID.ValueString(), state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The record set was not deleted", err)
	}
}

func (r *recordSetResource) takeOver(ctx context.Context, m recordSetResourceModel) request {
	return func() (*http.Response, error) {
		return r.api.TakeOverRecordSet(ctx, m.ZoneID.ValueString(), m.ID.ValueString())
	}
}

func (m recordSetModel) settings(ctx context.Context, diags *diag.Diagnostics) client.RecordSetSettings {
	settings := client.RecordSetSettings{
		Name:           m.Name.ValueString(),
		Type:           m.Type.ValueString(),
		Ttl:            m.TTL.ValueInt32(),
		ReverseRecords: m.ReverseRecords.ValueBoolPointer(),
	}
	diags.Append(m.Values.ElementsAs(ctx, &settings.Values, false)...)
	return settings
}

func newRecordSetModel(ctx context.Context, set client.RecordSet, diags *diag.Diagnostics) recordSetModel {
	values, problems := types.SetValueFrom(ctx, types.StringType, set.Values)
	diags.Append(problems...)
	model := recordSetModel{
		ID:             types.StringValue(set.Id),
		ZoneID:         types.StringValue(set.ZoneId),
		Name:           types.StringValue(set.Name),
		Type:           types.StringValue(set.Type),
		TTL:            types.Int32Value(set.Ttl),
		Values:         values,
		ReverseRecords: types.BoolValue(isSet(set.ReverseRecords)),
	}
	model.show(set.Values)
	return model
}

// ImportState separates the parts of the ID with spaces, because a name can
// have a slash or a comma. A space in a name is written \032.
func (r *recordSetResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	set, err := r.findImport(ctx, strings.Fields(req.ID))
	if err != nil {
		report(&resp.Diagnostics, "The record set was not imported", err)
		return
	}
	if isSet(set.Generated) {
		resp.Diagnostics.AddError("The record set was not imported", "Cadastre generates it, so OpenTofu cannot manage it. Manage the record sets with reverse_records = true instead.")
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

func isSet(flag *bool) bool { return flag != nil && *flag }

// warnOfConflicts tells about missing reverse records. An attribute for them
// would plan changes that OpenTofu cannot make.
func warnOfConflicts(set client.RecordSet, diags *diag.Diagnostics) {
	if set.ReverseConflicts == nil {
		return
	}
	for _, conflict := range *set.ReverseConflicts {
		diags.AddAttributeWarning(path.Root("reverse_records"), fmt.Sprintf("%s has no generated reverse record", conflict.Address), conflict.Reason)
	}
}
