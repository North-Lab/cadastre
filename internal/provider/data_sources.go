package provider

import (
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

var ownerTypes = map[string]attr.Type{"kind": types.StringType, "name": types.StringType}

func ownerAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Computed:    true,
		Description: "Who created the object or took it over, and so the only one who can change it. It is null for an object from before Cadastre recorded owners.",
		Attributes: map[string]schema.Attribute{
			"kind": schema.StringAttribute{Computed: true, Description: "What kind of owner it is, such as api-token or emergency-admin."},
			"name": schema.StringAttribute{Computed: true, Description: "The owner's name, such as the name of the API token."},
		},
	}
}

func newOwner(owner *client.Owner) types.Object {
	if owner == nil {
		return types.ObjectNull(ownerTypes)
	}
	return types.ObjectValueMust(ownerTypes, map[string]attr.Value{
		"kind": types.StringValue(owner.Kind), "name": types.StringValue(owner.Name),
	})
}

type zoneData struct{ configured }

func (d *zoneData) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = "cadastre_zone"
}

func (d *zoneData) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	setting := func(description string) schema.Int32Attribute {
		return schema.Int32Attribute{Computed: true, Description: description}
	}
	resp.Schema = schema.Schema{
		Description: "Finds a zone by its name.",
		Attributes: map[string]schema.Attribute{
			"id":      schema.StringAttribute{Computed: true, Description: zoneIDText},
			"owner":   ownerAttribute(),
			"name":    schema.StringAttribute{Required: true, Description: "The full name of the zone, in any spelling."},
			"overlay": schema.BoolAttribute{Computed: true, Description: overlayText},
			"soa": schema.SingleNestedAttribute{
				Computed:    true,
				Description: soaText,
				Attributes: map[string]schema.Attribute{
					"primary_server": schema.StringAttribute{Computed: true, Description: primaryServerText},
					"mailbox":        schema.StringAttribute{Computed: true, Description: mailboxText},
					"refresh":        setting(refreshText),
					"retry":          setting(retryText),
					"expire":         setting(expireText),
					"negative_ttl":   setting(negativeTTLText),
					"ttl":            setting(soaTTLText),
				},
			},
		},
	}
}

func (d *zoneData) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.use(req.ProviderData, &resp.Diagnostics)
}

func (d *zoneData) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var name types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("name"), &name)...)
	if resp.Diagnostics.HasError() {
		return
	}
	zone, err := findZone(ctx, d.api, name.ValueString())
	const summary = "The zone was not read"
	if errors.Is(err, errNoZone) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), summary, err.Error())
		return
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	found := zoneDataModel{newZoneModel(ctx, zone, &resp.Diagnostics), newOwner(zone.Owner)}
	found.Name = name
	resp.Diagnostics.Append(resp.State.Set(ctx, found)...)
}

type recordSetData struct{ configured }

func (d *recordSetData) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = "cadastre_record_set"
}

func (d *recordSetData) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Finds a record set by its zone, name and type.",
		Attributes: map[string]schema.Attribute{
			"owner":           ownerAttribute(),
			"generated":       schema.BoolAttribute{Computed: true, Description: "Whether Cadastre generates the record set for others with reverse_records. Such a PTR record set cannot be changed."},
			"reverse_records": schema.BoolAttribute{Computed: true, Description: reverseRecordsText},
			"reverse_conflicts": schema.ListNestedAttribute{
				Computed:    true,
				Description: "The addresses that have a reverse zone, but no generated PTR record, because something else is in the way.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"address": schema.StringAttribute{Computed: true, Description: "The address, as it is written in values."},
					"reason":  schema.StringAttribute{Computed: true, Description: "What is in the way."},
				}},
			},
			"id":      schema.StringAttribute{Computed: true, Description: recordSetIDText},
			"zone_id": schema.StringAttribute{Required: true, Description: recordZoneText},
			"name":    schema.StringAttribute{Required: true, Description: "The full name, in any spelling."},
			"type":    schema.StringAttribute{Required: true, Description: recordTypeText},
			"ttl":     schema.Int32Attribute{Computed: true, Description: recordTTLText},
			"values":  schema.SetAttribute{Computed: true, ElementType: types.StringType, Description: "Each value in zone-file syntax, as it was written."},
		},
	}
	for _, f := range typedFields {
		resp.Schema.Attributes[f.name] = f.dataAttribute()
	}
}

func (d *recordSetData) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.use(req.ProviderData, &resp.Diagnostics)
}

func (d *recordSetData) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var wanted recordSetDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &wanted)...)
	if resp.Diagnostics.HasError() {
		return
	}
	set, err := findRecordSet(ctx, d.api, wanted.ZoneID.ValueString(), wanted.Name.ValueString(), wanted.Type.ValueString())
	const summary = "The record set was not read"
	if isMissing(err) {
		resp.Diagnostics.AddAttributeError(path.Root("zone_id"), summary, err.Error())
		return
	}
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	found := recordSetDataModel{
		newRecordSetModel(ctx, set, &resp.Diagnostics), newOwner(set.Owner),
		types.BoolValue(isSet(set.Generated)), newReverseConflicts(set.ReverseConflicts),
	}
	found.Name = wanted.Name
	resp.Diagnostics.Append(resp.State.Set(ctx, found)...)
}

var reverseConflictTypes = map[string]attr.Type{"address": types.StringType, "reason": types.StringType}

func newReverseConflicts(conflicts *[]client.ReverseConflict) types.List {
	values := []attr.Value{}
	if conflicts != nil {
		for _, c := range *conflicts {
			values = append(values, types.ObjectValueMust(reverseConflictTypes, map[string]attr.Value{
				"address": types.StringValue(c.Address), "reason": types.StringValue(c.Reason),
			}))
		}
	}
	return types.ListValueMust(types.ObjectType{AttrTypes: reverseConflictTypes}, values)
}
