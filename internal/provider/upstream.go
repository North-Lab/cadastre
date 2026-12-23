package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

type upstreamResource struct {
	namedResource[upstreamModel, client.UpstreamSettings, client.Upstream, client.UpstreamList]
}

func newUpstreamResource() resource.Resource {
	return &upstreamResource{named[upstreamModel](namedAPI[client.UpstreamSettings, client.Upstream, client.UpstreamList]{
		kind:     "upstream",
		create:   (*client.Client).CreateUpstream,
		replace:  (*client.Client).ReplaceUpstream,
		get:      (*client.Client).GetUpstream,
		delete:   (*client.Client).DeleteUpstream,
		takeOver: (*client.Client).TakeOverUpstream,
		list:     (*client.Client).ListUpstreams,
		items:    func(l client.UpstreamList) []client.Upstream { return l.Upstreams },
		keys:     func(o client.Upstream) (id, name string) { return o.Id, o.Name },
	})}
}

type upstreamModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	Address          types.String `tfsdk:"address"`
	Protocol         types.String `tfsdk:"protocol"`
	TLSName          types.String `tfsdk:"tls_name"`
	Path             types.String `tfsdk:"path"`
	MixWithEncrypted types.Bool   `tfsdk:"mix_with_encrypted"`
	OnlyForRules     types.Bool   `tfsdk:"only_for_rules"`
	Takeover         types.Bool   `tfsdk:"takeover"`
}

func (r *upstreamResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_upstream"
}

func (r *upstreamResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A DNS server that Cadastre asks for names it does not hold.",
		Attributes: map[string]schema.Attribute{
			"id":                 idAttribute("The upstream's ID in Cadastre, which never changes."),
			"name":               schema.StringAttribute{Required: true, Description: "What people call the upstream: letters, digits, dots, hyphens and underscores. Upstreams are asked in the order of their names."},
			"address":            schema.StringAttribute{Required: true, Description: "The server's IP address, with a port if that is not the usual one, such as 192.0.2.53:5353 or [2001:db8::53]:5353. The usual ports are 53 for plain, 853 for dot and 443 for doh."},
			"protocol":           schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(string(wire.Plain)), Description: "How to ask the server: plain DNS (plain), DNS over TLS (dot), or DNS over HTTPS (doh). The default is plain."},
			"tls_name":           schema.StringAttribute{Optional: true, Description: "The host name that the server's certificate must have. dot and doh need it, and plain does not take it."},
			"path":               schema.StringAttribute{Optional: true, Description: "The path of the server's URL, for doh only. Left out, it is /dns-query."},
			"mix_with_encrypted": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Whether to ask this plain upstream even while there are encrypted ones. Otherwise it is left out as long as there is one. The default is false."},
			"only_for_rules":     schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Whether to ask this upstream only for the domains of forwarding rules that name it. Otherwise it is a default upstream, which is asked for every name that no rule covers. The default is false."},
			"takeover":           takeoverAttribute(),
		},
	}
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
	for _, optional := range []struct {
		field string
		value types.String
	}{{"tls_name", config.TLSName}, {"path", config.Path}} {
		if !optional.value.IsNull() && optional.value.ValueString() == "" {
			addFault(&resp.Diagnostics, invalidConfiguration, optional.field, "it is empty; leave it out instead")
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.Upstream{
		Name: config.Name.ValueString(), Address: config.Address.ValueString(), Protocol: wire.Protocol(config.Protocol.ValueString()),
		TLSName: config.TLSName.ValueString(), Path: config.Path.ValueString(), MixWithEncrypted: config.MixWithEncrypted.ValueBool(),
		OnlyForRules: config.OnlyForRules.ValueBool(),
	}.Check())
}

func (m upstreamModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m upstreamModel) settings(context.Context, *diag.Diagnostics) client.UpstreamSettings {
	protocol := client.UpstreamSettingsProtocol(m.Protocol.ValueString())
	return client.UpstreamSettings{
		Name: m.Name.ValueString(), Address: m.Address.ValueString(), Protocol: &protocol,
		TlsName: m.TLSName.ValueStringPointer(), Path: m.Path.ValueStringPointer(), MixWithEncrypted: m.MixWithEncrypted.ValueBoolPointer(),
		OnlyForRules: m.OnlyForRules.ValueBoolPointer(),
	}
}

func (m upstreamModel) showing(_ context.Context, u client.Upstream, _ *diag.Diagnostics) upstreamModel {
	shown := upstreamModel{
		ID: types.StringValue(u.Id), Name: types.StringValue(u.Name), Address: types.StringValue(u.Address),
		Protocol: types.StringValue(string(wire.Plain)), TLSName: types.StringPointerValue(u.TlsName), Path: types.StringPointerValue(u.Path),
		MixWithEncrypted: types.BoolValue(u.MixWithEncrypted != nil && *u.MixWithEncrypted),
		OnlyForRules:     types.BoolValue(u.OnlyForRules != nil && *u.OnlyForRules),
		Takeover:         m.Takeover,
	}
	if u.Protocol != nil {
		shown.Protocol = types.StringValue(string(*u.Protocol))
	}
	return shown
}
