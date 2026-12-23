package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/zones"
)

type zoneResource struct{ configured }

type zoneModel struct {
	ID      types.String `tfsdk:"id"`
	Name    types.String `tfsdk:"name"`
	Overlay types.Bool   `tfsdk:"overlay"`
	SOA     types.Object `tfsdk:"soa"`
}

type zoneResourceModel struct {
	zoneModel
	Takeover     types.Bool `tfsdk:"takeover"`
	ForceDestroy types.Bool `tfsdk:"force_destroy"`
}

type zoneDataModel struct {
	zoneModel
	Owner types.Object `tfsdk:"owner"`
}

type soaModel struct {
	PrimaryServer types.String `tfsdk:"primary_server"`
	Mailbox       types.String `tfsdk:"mailbox"`
	Refresh       types.Int32  `tfsdk:"refresh"`
	Retry         types.Int32  `tfsdk:"retry"`
	Expire        types.Int32  `tfsdk:"expire"`
	NegativeTTL   types.Int32  `tfsdk:"negative_ttl"`
	TTL           types.Int32  `tfsdk:"ttl"`
}

var soaTypes = map[string]attr.Type{
	"primary_server": types.StringType,
	"mailbox":        types.StringType,
	"refresh":        types.Int32Type,
	"retry":          types.Int32Type,
	"expire":         types.Int32Type,
	"negative_ttl":   types.Int32Type,
	"ttl":            types.Int32Type,
}

const (
	zoneIDText        = "The zone's ID in Cadastre, which never changes."
	overlayText       = "Whether a name without a record set in the zone is asked upstream, so that the zone overrides part of a public domain. Otherwise the zone is authoritative, and such a name does not exist."
	soaText           = "The settings of the zone's SOA record."
	primaryServerText = "The full name of the zone's primary server."
	mailboxText       = "The address of the person in charge, written as a name: the first dot stands for the @, and a dot before it is written \\."
	refreshText       = "Seconds between checks by a secondary server."
	retryText         = "Seconds before a secondary server repeats a failed check."
	expireText        = "Seconds after which a secondary server that gets no answer stops serving the zone."
	negativeTTLText   = "Seconds for which clients may remember that a name or type does not exist, unless ttl is shorter."
	soaTTLText        = "Seconds for which clients may remember the SOA record."
)

// The defaults of the API, which a test compares.
const (
	defaultMailbox     = "nobody.invalid."
	defaultRefresh     = 3600
	defaultRetry       = 1200
	defaultExpire      = 604800
	defaultNegativeTTL = 300
	defaultSOATTL      = 3600
)

func (r *zoneResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_zone"
}

func (r *zoneResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	setting := func(description string, otherwise int32) schema.Int32Attribute {
		return schema.Int32Attribute{Optional: true, Computed: true, Description: fmt.Sprintf("%s The default is %d.", description, otherwise)}
	}
	resp.Schema = schema.Schema{
		Description: "A domain whose records Cadastre holds itself. Deleting it also deletes every record set in it, and is refused while some belong to others.",
		Attributes: map[string]schema.Attribute{
			"takeover": takeoverAttribute(),
			"force_destroy": schema.BoolAttribute{
				Optional:    true,
				Description: "Whether deleting or replacing the zone also deletes the record sets in it that belong to others. It must be applied before it works.",
			},
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   zoneIDText,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:      true,
				Description:   "The full name of the zone. The trailing dot is optional.",
				PlanModifiers: []planmodifier.String{replaceIfOtherName()},
			},
			"overlay": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: overlayText + " The default is false.",
			},
			"soa": schema.SingleNestedAttribute{
				Optional:    true,
				Computed:    true,
				Description: soaText + " A setting that is left out has its default.",
				Attributes: map[string]schema.Attribute{
					"primary_server": schema.StringAttribute{Optional: true, Computed: true, Description: primaryServerText + " The default is the name of the zone."},
					"mailbox":        schema.StringAttribute{Optional: true, Computed: true, Description: mailboxText + " The default is " + defaultMailbox},
					"refresh":        setting(refreshText, defaultRefresh),
					"retry":          setting(retryText, defaultRetry),
					"expire":         setting(expireText, defaultExpire),
					"negative_ttl":   setting(negativeTTLText, defaultNegativeTTL),
					"ttl":            setting(soaTTLText, defaultSOATTL),
				},
			},
		},
	}
}

func (r *zoneResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

// ValidateConfig finds mistakes before a replacement deletes the old zone.
func (r *zoneResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config zoneResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	soa := config.soaWithDefaults(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	wanted := zones.Zone{Name: config.Name.ValueString(), SOA: zones.SOA{
		PrimaryServer: soa.PrimaryServer.ValueString(),
		Mailbox:       soa.Mailbox.ValueString(),
		Refresh:       checkSeconds(&resp.Diagnostics, "soa.refresh", soa.Refresh),
		Retry:         checkSeconds(&resp.Diagnostics, "soa.retry", soa.Retry),
		Expire:        checkSeconds(&resp.Diagnostics, "soa.expire", soa.Expire),
		NegativeTTL:   checkSeconds(&resp.Diagnostics, "soa.negative_ttl", soa.NegativeTTL),
		TTL:           checkSeconds(&resp.Diagnostics, "soa.ttl", soa.TTL),
	}}
	reportInvalid(&resp.Diagnostics, wanted.Check())
}

// ModifyPlan plans the default of each SOA setting that is left out. Without
// it, OpenTofu would keep the old value of a setting that is removed.
func (r *zoneResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var config zoneResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.SOA.IsUnknown() {
		return
	}
	soa := config.soaWithDefaults(ctx, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("soa"), soa)...)
}

// soaWithDefaults has the default of each setting that is left out.
func (m zoneModel) soaWithDefaults(ctx context.Context, diags *diag.Diagnostics) soaModel {
	var soa soaModel
	if !m.SOA.IsNull() {
		diags.Append(m.SOA.As(ctx, &soa, basetypes.ObjectAsOptions{})...)
	}
	text := func(value *types.String, otherwise types.String) {
		if value.IsNull() {
			*value = otherwise
		}
	}
	number := func(value *types.Int32, otherwise int32) {
		if value.IsNull() {
			*value = types.Int32Value(otherwise)
		}
	}
	text(&soa.PrimaryServer, m.Name)
	text(&soa.Mailbox, types.StringValue(defaultMailbox))
	number(&soa.Refresh, defaultRefresh)
	number(&soa.Retry, defaultRetry)
	number(&soa.Expire, defaultExpire)
	number(&soa.NegativeTTL, defaultNegativeTTL)
	number(&soa.TTL, defaultSOATTL)
	return soa
}

func (r *zoneResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan zoneResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	settings := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	zone, err := call[client.Zone](r.api.CreateZone(ctx, settings))
	if err != nil {
		report(&resp.Diagnostics, "The zone was not created", hintedImport(err, func() error {
			_, err := findZone(ctx, r.api, settings.Name)
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, zoneResourceModel{newZoneModel(ctx, zone, &resp.Diagnostics), plan.Takeover, plan.ForceDestroy})...)
}

func (r *zoneResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state zoneResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	zone, err := call[client.Zone](r.api.GetZone(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The zone was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, zoneResourceModel{newZoneModel(ctx, zone, &resp.Diagnostics), state.Takeover, state.ForceDestroy})...)
}

func (r *zoneResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan zoneResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	settings := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	zone, err := changeOwned[client.Zone](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceZone(ctx, plan.ID.ValueString(), settings)
	})
	if err != nil {
		report(&resp.Diagnostics, "The zone was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, zoneResourceModel{newZoneModel(ctx, zone, &resp.Diagnostics), plan.Takeover, plan.ForceDestroy})...)
}

func (r *zoneResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state zoneResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteZone(ctx, state.ID.ValueString(), &client.DeleteZoneParams{Force: state.ForceDestroy.ValueBoolPointer()})
	})
	if err != nil {
		report(&resp.Diagnostics, "The zone was not deleted", err)
	}
}

func (r *zoneResource) takeOver(ctx context.Context, m zoneResourceModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverZone(ctx, m.ID.ValueString()) }
}

func (m zoneModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ZoneSettings {
	var soa soaModel
	diags.Append(m.SOA.As(ctx, &soa, basetypes.ObjectAsOptions{})...)
	return client.ZoneSettings{Name: m.Name.ValueString(), Overlay: m.Overlay.ValueBoolPointer(), Soa: &client.SOA{
		PrimaryServer: soa.PrimaryServer.ValueStringPointer(),
		Mailbox:       soa.Mailbox.ValueStringPointer(),
		Refresh:       soa.Refresh.ValueInt32Pointer(),
		Retry:         soa.Retry.ValueInt32Pointer(),
		Expire:        soa.Expire.ValueInt32Pointer(),
		NegativeTtl:   soa.NegativeTTL.ValueInt32Pointer(),
		Ttl:           soa.TTL.ValueInt32Pointer(),
	}}
}

func newZoneModel(ctx context.Context, zone client.Zone, diags *diag.Diagnostics) zoneModel {
	model := zoneModel{ID: types.StringValue(zone.Id), Name: types.StringValue(zone.Name), Overlay: types.BoolPointerValue(zone.Overlay), SOA: types.ObjectNull(soaTypes)}
	if zone.Soa == nil {
		return model
	}
	soa, problems := types.ObjectValueFrom(ctx, soaTypes, soaModel{
		PrimaryServer: types.StringPointerValue(zone.Soa.PrimaryServer),
		Mailbox:       types.StringPointerValue(zone.Soa.Mailbox),
		Refresh:       types.Int32PointerValue(zone.Soa.Refresh),
		Retry:         types.Int32PointerValue(zone.Soa.Retry),
		Expire:        types.Int32PointerValue(zone.Soa.Expire),
		NegativeTTL:   types.Int32PointerValue(zone.Soa.NegativeTtl),
		TTL:           types.Int32PointerValue(zone.Soa.Ttl),
	})
	diags.Append(problems...)
	model.SOA = soa
	return model
}

func (r *zoneResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	zone, err := findZoneByIDOrName(ctx, r.api, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The zone was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, zoneResourceModel{zoneModel: newZoneModel(ctx, zone, &resp.Diagnostics)})...)
}
