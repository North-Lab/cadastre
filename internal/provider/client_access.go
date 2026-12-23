package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const clientAccessID = string(client.ClientAccessIdClientAccess)

type clientAccessResource struct {
	settingResource[clientAccessModel, client.ClientAccessSettings, client.ClientAccess]
}

func newClientAccessResource() resource.Resource {
	return &clientAccessResource{setting[clientAccessModel](settingAPI[client.ClientAccessSettings]{
		id: clientAccessID, subject: "Client access", defaults: "its defaults",
		create: (*client.Client).CreateClientAccess, replace: (*client.Client).ReplaceClientAccess,
		get: (*client.Client).GetClientAccess, reset: (*client.Client).ResetClientAccess, takeOver: (*client.Client).TakeOverClientAccess,
	})}
}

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
			"id": idAttribute("Always " + clientAccessID + "."),
			"allowed_ranges": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "Address ranges, such as 192.0.2.0/24 or 2001:db8::/32. They replace the defaults. A client outside all of them is refused, for local zones too.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *clientAccessResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config clientAccessModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	var ranges []string
	resp.Diagnostics.Append(config.AllowedRanges.ElementsAs(ctx, &ranges, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.ClientAccess{AllowedRanges: ranges}.Check())
}

func (m clientAccessModel) wantsTakeover() types.Bool { return m.Takeover }

func (m clientAccessModel) settings() client.ClientAccessSettings {
	var wanted client.ClientAccessSettings
	for _, element := range m.AllowedRanges.Elements() {
		wanted.AllowedRanges = append(wanted.AllowedRanges, element.(types.String).ValueString())
	}
	return wanted
}

func (m clientAccessModel) showing(access client.ClientAccess) clientAccessModel {
	var ranges []attr.Value
	for _, r := range access.AllowedRanges {
		ranges = append(ranges, types.StringValue(r))
	}
	return clientAccessModel{types.StringValue(string(access.Id)), types.SetValueMust(types.StringType, ranges), m.Takeover}
}
