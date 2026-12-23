package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

type upstreamResource struct{ configured }

type upstreamModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	Address          types.String `tfsdk:"address"`
	Protocol         types.String `tfsdk:"protocol"`
	TLSName          types.String `tfsdk:"tls_name"`
	Path             types.String `tfsdk:"path"`
	MixWithEncrypted types.Bool   `tfsdk:"mix_with_encrypted"`
}

func (r *upstreamResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_upstream"
}

func (r *upstreamResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A DNS server that Cadastre asks for names it does not hold.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The upstream's ID in Cadastre, which never changes.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name":               schema.StringAttribute{Required: true, Description: "What people call the upstream: letters, digits, dots, hyphens and underscores. Upstreams are asked in the order of their names."},
			"address":            schema.StringAttribute{Required: true, Description: "The server's IP address, with a port if that is not the usual one, such as 192.0.2.53:5353 or [2001:db8::53]:5353. The usual ports are 53 for plain, 853 for dot and 443 for doh."},
			"protocol":           schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(string(wire.Plain)), Description: "How to ask the server: plain DNS (plain), DNS over TLS (dot), or DNS over HTTPS (doh). The default is plain."},
			"tls_name":           schema.StringAttribute{Optional: true, Description: "The host name that the server's certificate must have. dot and doh need it, and plain does not take it."},
			"path":               schema.StringAttribute{Optional: true, Description: "The path of the server's URL, for doh only. Left out, it is /dns-query."},
			"mix_with_encrypted": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Whether to ask this plain upstream even while there are encrypted ones. Otherwise it is not in use as long as there is one. The default is false."},
		},
	}
}

func (r *upstreamResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *upstreamResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config upstreamModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for field, value := range map[string]types.String{"tls_name": config.TLSName, "path": config.Path} {
		if !value.IsNull() && value.ValueString() == "" {
			addFault(&resp.Diagnostics, invalidConfiguration, field, "it is empty; leave it out instead")
			return
		}
	}
	reportInvalid(&resp.Diagnostics, settings.Upstream{
		Name: config.Name.ValueString(), Address: config.Address.ValueString(), Protocol: wire.Protocol(config.Protocol.ValueString()),
		TLSName: config.TLSName.ValueString(), Path: config.Path.ValueString(), MixWithEncrypted: config.MixWithEncrypted.ValueBool(),
	}.Check())
}

func (r *upstreamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan upstreamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	upstream, err := call[client.Upstream](r.api.CreateUpstream(ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The upstream was not created", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream))...)
}

func (r *upstreamResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state upstreamModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	upstream, err := call[client.Upstream](r.api.GetUpstream(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The upstream was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream))...)
}

func (r *upstreamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan upstreamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	upstream, err := call[client.Upstream](r.api.ReplaceUpstream(ctx, plan.ID.ValueString(), plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The upstream was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream))...)
}

func (r *upstreamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state upstreamModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := read(r.api.DeleteUpstream(ctx, state.ID.ValueString())); err != nil && !isMissing(err) {
		report(&resp.Diagnostics, "The upstream was not deleted", err)
	}
}

func (r *upstreamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "The upstream was not imported"
	list, err := call[client.UpstreamList](r.api.ListUpstreams(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	i := slices.IndexFunc(list.Upstreams, func(u client.Upstream) bool { return u.Id == req.ID })
	if i < 0 {
		i = slices.IndexFunc(list.Upstreams, func(u client.Upstream) bool { return u.Name == req.ID })
	}
	if i < 0 {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("there is no upstream with the name or ID %q", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(list.Upstreams[i]))...)
}

func (m upstreamModel) settings() client.UpstreamSettings {
	protocol := client.UpstreamSettingsProtocol(m.Protocol.ValueString())
	return client.UpstreamSettings{
		Name: m.Name.ValueString(), Address: m.Address.ValueString(), Protocol: &protocol,
		TlsName: m.TLSName.ValueStringPointer(), Path: m.Path.ValueStringPointer(), MixWithEncrypted: m.MixWithEncrypted.ValueBoolPointer(),
	}
}

func newUpstreamModel(u client.Upstream) upstreamModel {
	m := upstreamModel{
		ID: types.StringValue(u.Id), Name: types.StringValue(u.Name), Address: types.StringValue(u.Address),
		Protocol: types.StringValue(string(wire.Plain)), TLSName: types.StringPointerValue(u.TlsName), Path: types.StringPointerValue(u.Path),
		MixWithEncrypted: types.BoolValue(u.MixWithEncrypted != nil && *u.MixWithEncrypted),
	}
	if u.Protocol != nil {
		m.Protocol = types.StringValue(string(*u.Protocol))
	}
	return m
}
