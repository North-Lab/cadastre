package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

const staleAnswersID = string(client.StaleAnswersIdStaleAnswers)

type staleAnswersResource struct {
	settingResource[staleAnswersModel, client.StaleAnswersSettings, client.StaleAnswers]
}

func newStaleAnswersResource() resource.Resource {
	return &staleAnswersResource{setting[staleAnswersModel](settingAPI[client.StaleAnswersSettings]{
		id: staleAnswersID, subject: "The setting for stale answers", defaults: "its default",
		create: (*client.Client).CreateStaleAnswers, replace: (*client.Client).ReplaceStaleAnswers,
		get: (*client.Client).GetStaleAnswers, reset: (*client.Client).ResetStaleAnswers, takeOver: (*client.Client).TakeOverStaleAnswers,
	})}
}

type staleAnswersModel struct {
	ID       types.String `tfsdk:"id"`
	MaxAge   types.Int32  `tfsdk:"max_age"`
	Takeover types.Bool   `tfsdk:"takeover"`
}

func (r *staleAnswersResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_stale_answers"
}

func (r *staleAnswersResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "How long after its TTL an answer may still be used while no upstream answers. There is only one, and deleting it brings back the default, which is 1 day.",
		Attributes: map[string]schema.Attribute{
			"id":       idAttribute("Always " + staleAnswersID + "."),
			"max_age":  schema.Int32Attribute{Required: true, Description: "For how many seconds after its TTL has ended an answer may still be used, up to 604800, which is 7 days. 0 means never."},
			"takeover": takeoverAttribute(),
		},
	}
}

func (r *staleAnswersResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config staleAnswersModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	maxAge := checkSeconds(&resp.Diagnostics, "max_age", config.MaxAge)
	reportInvalid(&resp.Diagnostics, settings.StaleAnswers{MaxAge: maxAge}.Check())
}

func (m staleAnswersModel) wantsTakeover() types.Bool { return m.Takeover }

func (m staleAnswersModel) settings() client.StaleAnswersSettings {
	return client.StaleAnswersSettings{MaxAge: m.MaxAge.ValueInt32()}
}

func (m staleAnswersModel) showing(a client.StaleAnswers) staleAnswersModel {
	return staleAnswersModel{types.StringValue(string(a.Id)), types.Int32Value(a.MaxAge), m.Takeover}
}
