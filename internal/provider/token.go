package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/tokens"
)

type tokenResource struct{ configured }

type tokenModel struct {
	ID        types.String `tfsdk:"id"`
	Name      types.String `tfsdk:"name"`
	Role      types.String `tfsdk:"role"`
	ExpiresAt types.String `tfsdk:"expires_at"`
	Value     types.String `tfsdk:"value"`
	Takeover  types.Bool   `tfsdk:"takeover"`
}

func (r *tokenResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_api_token"
}

func (r *tokenResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "An API token. Deleting it revokes it at once.",
		Attributes: map[string]schema.Attribute{
			"id":         schema.StringAttribute{Computed: true, Description: "The token's ID in Cadastre, which never changes.", PlanModifiers: keep},
			"name":       schema.StringAttribute{Required: true, Description: "What uses the token. No other token can have the same name."},
			"role":       schema.StringAttribute{Required: true, Description: "admin, which can do everything, or read-only, which can change nothing."},
			"expires_at": schema.StringAttribute{Required: true, Description: "The time from which the token no longer works, in RFC 3339 form, such as 2027-01-31T00:00:00Z."},
			"value":      schema.StringAttribute{Computed: true, Sensitive: true, Description: "The secret itself, which OpenTofu keeps in its state. It is null after an import, because Cadastre keeps only its hash.", PlanModifiers: keep},
			"takeover":   takeoverAttribute(),
		},
	}
}

func (r *tokenResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *tokenResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config tokenModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, tokens.Token{
		Name: config.Name.ValueString(), Role: tokens.Role(config.Role.ValueString()), ExpiresAt: config.ExpiresAt.ValueString(),
	}.Check())
}

// ModifyPlan finds an expiry that the node would refuse, before a replacement
// revokes the old token. A token that exists may have expired.
func (r *tokenResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var before, planned types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("expires_at"), &planned)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("expires_at"), &before)...)
	}
	if resp.Diagnostics.HasError() || planned.IsUnknown() || planned.Equal(before) {
		return
	}
	reportInvalid(&resp.Diagnostics, tokens.CheckExpiry(planned.ValueString(), time.Now()))
}

func (r *tokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan tokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	created, err := call[client.CreatedAPIToken](r.api.CreateApiToken(ctx, plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, "The token was not created", hintedImport(err, func() error {
			_, err := findTokenByIDOrName(ctx, r.api, plan.Name.ValueString())
			return err
		}))
		return
	}
	token := client.APIToken{Id: created.Id, Name: created.Name, Role: client.APITokenRole(created.Role), ExpiresAt: created.ExpiresAt}
	resp.Diagnostics.Append(resp.State.Set(ctx, newTokenModel(token, types.StringValue(created.Value), plan.Takeover))...)
}

func (r *tokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state tokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	token, err := call[client.APIToken](r.api.GetApiToken(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The token was not read", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newTokenModel(token, state.Value, state.Takeover))...)
}

func (r *tokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan tokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	const summary = "The token was not changed"
	if err := r.takeOver(ctx, plan); err != nil {
		report(&resp.Diagnostics, summary, err)
		return
	}
	token, err := call[client.APIToken](r.api.ReplaceApiToken(ctx, plan.ID.ValueString(), plan.settings()))
	if err != nil {
		report(&resp.Diagnostics, summary, hinted(err, takeoverHint))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newTokenModel(token, plan.Value, plan.Takeover))...)
}

func (r *tokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state tokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.takeOver(ctx, state)
	if err == nil {
		_, err = read(r.api.DeleteApiToken(ctx, state.ID.ValueString()))
	}
	if err != nil && !isMissing(err) {
		report(&resp.Diagnostics, "The token was not revoked", hinted(err, takeoverHint))
	}
}

func (r *tokenResource) takeOver(ctx context.Context, m tokenModel) error {
	return takeOver(m.Takeover, func() (*http.Response, error) { return r.api.TakeOverApiToken(ctx, m.ID.ValueString()) })
}

func (r *tokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	token, err := findTokenByIDOrName(ctx, r.api, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The token was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newTokenModel(token, types.StringNull(), types.BoolNull()))...)
}

func findTokenByIDOrName(ctx context.Context, api *client.Client, text string) (client.APIToken, error) {
	list, err := call[client.APITokenList](api.ListApiTokens(ctx))
	if err != nil {
		return client.APIToken{}, err
	}
	i := slices.IndexFunc(list.Tokens, func(t client.APIToken) bool { return t.Id == text })
	if i < 0 {
		i = slices.IndexFunc(list.Tokens, func(t client.APIToken) bool { return t.Name == text })
	}
	if i < 0 {
		return client.APIToken{}, fmt.Errorf("there is no token with the name or ID %q", text)
	}
	return list.Tokens[i], nil
}

func (m tokenModel) settings() client.APITokenSettings {
	return client.APITokenSettings{Name: m.Name.ValueString(), Role: client.APITokenSettingsRole(m.Role.ValueString()), ExpiresAt: m.ExpiresAt.ValueString()}
}

// newTokenModel takes the value apart from the token, because the API shows it
// only once.
func newTokenModel(token client.APIToken, value types.String, takeover types.Bool) tokenModel {
	return tokenModel{
		ID: types.StringValue(token.Id), Name: types.StringValue(token.Name), Role: types.StringValue(string(token.Role)),
		ExpiresAt: types.StringValue(token.ExpiresAt), Value: value, Takeover: takeover,
	}
}
