package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

const queryLogID = string(client.QueryLogIdQueryLog)

type queryLogResource struct {
	settingResource[queryLogModel, client.QueryLogSettings, client.QueryLog]
}

func newQueryLogResource() resource.Resource {
	return &queryLogResource{setting[queryLogModel](settingAPI[client.QueryLogSettings]{
		id: queryLogID, subject: "The setting for the query log", defaults: "its default",
		create: (*client.Client).CreateQueryLog, replace: (*client.Client).ReplaceQueryLog,
		get: (*client.Client).GetQueryLog, reset: (*client.Client).ResetQueryLog, takeOver: (*client.Client).TakeOverQueryLog,
	})}
}

type queryLogModel struct {
	ID       types.String `tfsdk:"id"`
	Enabled  types.Bool   `tfsdk:"enabled"`
	Takeover types.Bool   `tfsdk:"takeover"`
}

func (r *queryLogResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_query_log"
}

func (r *queryLogResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Whether every node logs each query. There is only one, and deleting it brings back the default, which is not to.",
		Attributes: map[string]schema.Attribute{
			"id":       idAttribute("Always " + queryLogID + "."),
			"enabled":  schema.BoolAttribute{Required: true, Description: "Whether every node writes a line to its log for each query, with the address of the client and the name that it asked for."},
			"takeover": takeoverAttribute(),
		},
	}
}

func (m queryLogModel) wantsTakeover() types.Bool { return m.Takeover }

func (m queryLogModel) settings() client.QueryLogSettings {
	return client.QueryLogSettings{Enabled: m.Enabled.ValueBool()}
}

func (m queryLogModel) showing(l client.QueryLog) queryLogModel {
	return queryLogModel{types.StringValue(string(l.Id)), types.BoolValue(l.Enabled), m.Takeover}
}
