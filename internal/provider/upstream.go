package provider

import (
	"context"
	"fmt"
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
	ID      types.String `tfsdk:"id"`
	Name    types.String `tfsdk:"name"`
	Address types.String `tfsdk:"address"`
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
			"name":    schema.StringAttribute{Required: true, Description: "What people call the upstream: letters, digits, dots, hyphens and underscores. Upstreams are asked in the order of their names."},
			"address": schema.StringAttribute{Required: true, Description: "The server's IP address, with a port if that is not 53, such as 192.0.2.53:5353 or [2001:db8::53]:5353."},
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
	return client.UpstreamSettings{Name: m.Name.ValueString(), Address: m.Address.ValueString()}
}

func newUpstreamModel(u client.Upstream) upstreamModel {
	return upstreamModel{types.StringValue(u.Id), types.StringValue(u.Name), types.StringValue(u.Address)}
}
