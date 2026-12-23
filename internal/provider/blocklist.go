package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/filtering"
)

type blocklistResource struct {
	namedResource[blocklistModel, client.BlocklistSettings, client.Blocklist, client.BlocklistList]
}

func newBlocklistResource() resource.Resource {
	return &blocklistResource{named[blocklistModel](namedAPI[client.BlocklistSettings, client.Blocklist, client.BlocklistList]{
		kind:     "blocklist",
		create:   (*client.Client).CreateBlocklist,
		replace:  (*client.Client).ReplaceBlocklist,
		get:      (*client.Client).GetBlocklist,
		delete:   (*client.Client).DeleteBlocklist,
		takeOver: (*client.Client).TakeOverBlocklist,
		list:     (*client.Client).ListBlocklists,
		items:    func(l client.BlocklistList) []client.Blocklist { return l.Blocklists },
		keys:     func(o client.Blocklist) (id, name string) { return o.Id, o.Name },
	})}
}

type blocklistModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	URL      types.String `tfsdk:"url"`
	Takeover types.Bool   `tfsdk:"takeover"`
}

func (r *blocklistResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_blocklist"
}

func (r *blocklistResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A list of domains that each node downloads and keeps up to date, for filtering policies to block. It cannot be deleted while a filtering policy has it.",
		Attributes: map[string]schema.Attribute{
			"id":       idAttribute("The blocklist's ID in Cadastre, which never changes."),
			"name":     schema.StringAttribute{Required: true, Description: "What people call the blocklist: letters, digits, dots, hyphens and underscores."},
			"url":      schema.StringAttribute{Required: true, Description: "Where to download the list, over https or http. The last good copy stays in use until the list from another URL is there."},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *blocklistResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config blocklistModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, filtering.Blocklist{Name: config.Name.ValueString(), URL: config.URL.ValueString()}.Check())
}

func (m blocklistModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m blocklistModel) settings(context.Context, *diag.Diagnostics) client.BlocklistSettings {
	return client.BlocklistSettings{Name: m.Name.ValueString(), Url: m.URL.ValueString()}
}

func (m blocklistModel) showing(_ context.Context, b client.Blocklist, _ *diag.Diagnostics) blocklistModel {
	return blocklistModel{types.StringValue(b.Id), types.StringValue(b.Name), types.StringValue(b.Url), m.Takeover}
}
