package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

type upstreamResource struct{ configured }

type upstreamModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	Address  types.String `tfsdk:"address"`
	Takeover types.Bool   `tfsdk:"takeover"`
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
			"name":     schema.StringAttribute{Required: true, Description: "What people call the upstream: letters, digits, dots, hyphens and underscores. Upstreams are asked in the order of their names."},
			"address":  schema.StringAttribute{Required: true, Description: "The server's IP address, with a port if that is not 53, such as 192.0.2.53:5353 or [2001:db8::53]:5353."},
			"takeover": takeoverAttribute(),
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
	reportInvalid(&resp.Diagnostics, settings.Upstream{Name: config.Name.ValueString(), Address: config.Address.ValueString()}.Check())
}

func (r *upstreamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan upstreamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	upstream, err := call[client.Upstream](r.api.CreateUpstream(ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The upstream was not created", hintedImport(err, func() error {
			_, err := findUpstreamByIDOrName(ctx, r.api, plan.Name.ValueString())
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream, plan.Takeover))...)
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
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream, state.Takeover))...)
}

func (r *upstreamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan upstreamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	const summary = "The upstream was not changed"
	if err := r.takeOver(ctx, plan); err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	upstream, err := call[client.Upstream](r.api.ReplaceUpstream(ctx, plan.ID.ValueString(), plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, summary, hinted(err, takeoverHint))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream, plan.Takeover))...)
}

func (r *upstreamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state upstreamModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.takeOver(ctx, state)
	if err == nil {
		_, err = read(r.api.DeleteUpstream(ctx, state.ID.ValueString()))
	}
	if err != nil && !isMissing(err) {
		report(&resp.Diagnostics, "The upstream was not deleted", hinted(err, takeoverHint))
	}
}

func (r *upstreamResource) takeOver(ctx context.Context, m upstreamModel) error {
	return takeOver(m.Takeover, func() (*http.Response, error) { return r.api.TakeOverUpstream(ctx, m.ID.ValueString()) })
}

func (r *upstreamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	upstream, err := findUpstreamByIDOrName(ctx, r.api, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The upstream was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpstreamModel(upstream, types.BoolNull()))...)
}

func findUpstreamByIDOrName(ctx context.Context, api *client.Client, text string) (client.Upstream, error) {
	list, err := call[client.UpstreamList](api.ListUpstreams(ctx))
	if err != nil {
		return client.Upstream{}, err
	}
	i := slices.IndexFunc(list.Upstreams, func(u client.Upstream) bool { return u.Id == text })
	if i < 0 {
		i = slices.IndexFunc(list.Upstreams, func(u client.Upstream) bool { return u.Name == text })
	}
	if i < 0 {
		return client.Upstream{}, fmt.Errorf("there is no upstream with the name or ID %q", text)
	}
	return list.Upstreams[i], nil
}

func (m upstreamModel) settings() client.UpstreamSettings {
	return client.UpstreamSettings{Name: m.Name.ValueString(), Address: m.Address.ValueString()}
}

func newUpstreamModel(u client.Upstream, takeover types.Bool) upstreamModel {
	return upstreamModel{types.StringValue(u.Id), types.StringValue(u.Name), types.StringValue(u.Address), takeover}
}
