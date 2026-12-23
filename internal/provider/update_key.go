package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

type updateKeyResource struct{ configured }

type updateKeyModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Algorithm     types.String `tfsdk:"algorithm"`
	Secret        types.String `tfsdk:"secret"`
	SecretVersion types.Int64  `tfsdk:"secret_version"`
	Zones         types.Set    `tfsdk:"zones"`
	Names         types.Set    `tfsdk:"names"`
	Types         types.Set    `tfsdk:"types"`
	Takeover      types.Bool   `tfsdk:"takeover"`
}

func (r *updateKeyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_update_key"
}

func (r *updateKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A TSIG key that signs DNS updates (RFC 2136), and what those may change.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The key's ID in Cadastre, which never changes.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{Required: true, Description: "The name that DNS software sends with a signature. No other update key can have the same name."},
			"algorithm": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString(string(wire.HMACSHA256)),
				Description: "How the key signs: hmac-sha256, which is the default, hmac-sha384 or hmac-sha512.",
			},
			"secret":         schema.StringAttribute{Required: true, Sensitive: true, Description: "The secret, in base64, of at least 16 bytes. OpenTofu keeps it in its state. It is null there after an import, or when something else has changed the secret, because Cadastre never shows it."},
			"secret_version": schema.Int64Attribute{Computed: true, Description: "A number that increases when the secret changes."},
			"zones":          schema.SetAttribute{Required: true, ElementType: types.StringType, Description: "The names of the zones that the key may change. They need not exist yet."},
			"names":          schema.SetAttribute{Optional: true, ElementType: types.StringType, Description: "The full names that the key may change. A first label of * stands for every name below the rest, at any depth. Without it, the key may change every name in its zones."},
			"types":          schema.SetAttribute{Optional: true, ElementType: types.StringType, Description: "The record types that the key may change. Without it, the key may change every type."},
			"takeover":       takeoverAttribute(),
		},
	}
}

func (r *updateKeyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.use(req.ProviderData, &resp.Diagnostics)
}

func (r *updateKeyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var config updateKeyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if config.Algorithm.IsNull() {
		config.Algorithm = types.StringValue(string(wire.HMACSHA256))
	}
	wanted := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	key := updatekeys.Key{Name: wanted.Name, Algorithm: wire.Algorithm(*wanted.Algorithm), Zones: wanted.Zones}
	if wanted.Names != nil {
		key.Names = *wanted.Names
	}
	if wanted.Types != nil {
		key.Types = *wanted.Types
	}
	reportInvalid(&resp.Diagnostics, key.Check())
	_, err := updatekeys.ReadSecret(wanted.Secret)
	reportInvalid(&resp.Diagnostics, err)
}

func (r *updateKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan updateKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	key, err := call[client.UpdateKey](r.api.CreateUpdateKey(ctx, wanted))
	if err != nil {
		report(&resp.Diagnostics, "The update key was not created", hintedImport(err, func() error {
			_, err := findUpdateKeyByIDOrName(ctx, r.api, plan.Name.ValueString())
			return err
		}))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpdateKeyModel(key, plan.Secret, plan.Takeover))...)
}

// Read forgets the secret when it is no longer the node's, so that the plan
// shows a change.
func (r *updateKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state updateKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, err := call[client.UpdateKey](r.api.GetUpdateKey(ctx, state.ID.ValueString()))
	if isMissing(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		report(&resp.Diagnostics, "The update key was not read", err)
		return
	}
	secret := state.Secret
	if key.SecretVersion != state.SecretVersion.ValueInt64() {
		secret = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpdateKeyModel(key, secret, state.Takeover))...)
}

func (r *updateKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan updateKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	wanted := plan.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	key, err := changeOwned[client.UpdateKey](plan.Takeover, r.takeOver(ctx, plan), func() (*http.Response, error) {
		return r.api.ReplaceUpdateKey(ctx, plan.ID.ValueString(), client.ChangedUpdateKey{
			Name: wanted.Name, Algorithm: (*client.ChangedUpdateKeyAlgorithm)(wanted.Algorithm), Secret: &wanted.Secret,
			Zones: wanted.Zones, Names: wanted.Names, Types: wanted.Types,
		})
	})
	if err != nil {
		report(&resp.Diagnostics, "The update key was not changed", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpdateKeyModel(key, plan.Secret, plan.Takeover))...)
}

func (r *updateKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state updateKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := deleteOwned(state.Takeover, r.takeOver(ctx, state), func() (*http.Response, error) {
		return r.api.DeleteUpdateKey(ctx, state.ID.ValueString())
	})
	if err != nil {
		report(&resp.Diagnostics, "The update key was not deleted", err)
	}
}

func (r *updateKeyResource) takeOver(ctx context.Context, m updateKeyModel) request {
	return func() (*http.Response, error) { return r.api.TakeOverUpdateKey(ctx, m.ID.ValueString()) }
}

func (r *updateKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	key, err := findUpdateKeyByIDOrName(ctx, r.api, req.ID)
	if err != nil {
		report(&resp.Diagnostics, "The update key was not imported", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newUpdateKeyModel(key, types.StringNull(), types.BoolNull()))...)
}

func findUpdateKeyByIDOrName(ctx context.Context, api *client.Client, text string) (client.UpdateKey, error) {
	list, err := call[client.UpdateKeyList](api.ListUpdateKeys(ctx))
	if err != nil {
		return client.UpdateKey{}, err
	}
	i := slices.IndexFunc(list.UpdateKeys, func(k client.UpdateKey) bool { return k.Id == text })
	if i < 0 {
		i = slices.IndexFunc(list.UpdateKeys, func(k client.UpdateKey) bool { return sameName(k.Name, text) })
	}
	if i < 0 {
		return client.UpdateKey{}, fmt.Errorf("there is no update key with the name or ID %q", text)
	}
	return list.UpdateKeys[i], nil
}

func (m updateKeyModel) settings(ctx context.Context, diags *diag.Diagnostics) client.NewUpdateKey {
	wanted := client.NewUpdateKey{
		Name: m.Name.ValueString(), Algorithm: new(client.NewUpdateKeyAlgorithm(m.Algorithm.ValueString())), Secret: m.Secret.ValueString(),
	}
	diags.Append(m.Zones.ElementsAs(ctx, &wanted.Zones, false)...)
	optional := func(from types.Set) *[]string {
		if from.IsNull() {
			return nil
		}
		list := []string{}
		diags.Append(from.ElementsAs(ctx, &list, false)...)
		return &list
	}
	wanted.Names, wanted.Types = optional(m.Names), optional(m.Types)
	return wanted
}

func textSet(list *[]string) types.Set {
	if list == nil {
		return types.SetNull(types.StringType)
	}
	elements := make([]attr.Value, len(*list))
	for i, text := range *list {
		elements[i] = types.StringValue(text)
	}
	return types.SetValueMust(types.StringType, elements)
}

// newUpdateKeyModel takes the secret apart from the key, because the API never
// shows it.
func newUpdateKeyModel(k client.UpdateKey, secret types.String, takeover types.Bool) updateKeyModel {
	return updateKeyModel{
		ID: types.StringValue(k.Id), Name: types.StringValue(k.Name), Algorithm: types.StringPointerValue((*string)(k.Algorithm)),
		Secret: secret, SecretVersion: types.Int64Value(k.SecretVersion),
		Zones: textSet(&k.Zones), Names: textSet(k.Names), Types: textSet(k.Types), Takeover: takeover,
	}
}
