package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

const queryLogID = string(client.QueryLogIdQueryLog)

// queryLogResource always exists, as clientAccessResource does.
type queryLogResource struct{ configured }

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

func (r *queryLogResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

// Create leaves it to the node to refuse when something else has set it,
// as for client access.
func (r *queryLogResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan queryLogModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	log, err := call[client.QueryLog](r.api.CreateQueryLog(ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The setting for the query log was not created", hintedSingletonImport(err, queryLogID))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newQueryLogModel(log, plan.Takeover))...)
}

func (r *queryLogResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state queryLogModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	log, err := call[client.QueryLog](r.api.GetQueryLog(ctx))
	if err != nil {
		report(&resp.Diagnostics, "The setting for the query log was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newQueryLogModel(log, state.Takeover))...)
}

func (r *queryLogResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan queryLogModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	log, err := changeOwned[client.QueryLog](plan.Takeover, r.takeOver(ctx), func() (*http.Response, error) {
		return r.api.ReplaceQueryLog(ctx, plan.settings())
	})
	if err != nil {
		report(&resp.Diagnostics, "The setting for the query log was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newQueryLogModel(log, plan.Takeover))...)
}

func (r *queryLogResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state queryLogModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx), func() (*http.Response, error) { return r.api.ResetQueryLog(ctx) })
	if err != nil {
		report(&resp.Diagnostics, "The setting for the query log was not reset to its default", err)
	}
}

func (r *queryLogResource) takeOver(ctx context.Context) request {
	return func() (*http.Response, error) { return r.api.TakeOverQueryLog(ctx) }
}

func (r *queryLogResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	const summary = "The setting for the query log was not imported"
	if err := checkSettingID(queryLogID, req.ID); err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	log, err := call[client.QueryLog](r.api.GetQueryLog(ctx))
	if err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newQueryLogModel(log, types.BoolNull()))...)
}

func (m queryLogModel) settings() client.QueryLogSettings {
	return client.QueryLogSettings{Enabled: m.Enabled.ValueBool()}
}

func newQueryLogModel(l client.QueryLog, takeover types.Bool) queryLogModel {
	return queryLogModel{types.StringValue(string(l.Id)), types.BoolValue(l.Enabled), takeover}
}
