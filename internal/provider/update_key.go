package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

type updateKeyResource struct {
	namedResource[updateKeyModel, client.NewUpdateKey, client.UpdateKey, client.UpdateKeyList]
}

func newUpdateKeyResource() resource.Resource {
	return &updateKeyResource{named[updateKeyModel](namedAPI[client.NewUpdateKey, client.UpdateKey, client.UpdateKeyList]{
		kind:     "update key",
		create:   (*client.Client).CreateUpdateKey,
		replace:  replaceUpdateKey,
		get:      (*client.Client).GetUpdateKey,
		delete:   (*client.Client).DeleteUpdateKey,
		takeOver: (*client.Client).TakeOverUpdateKey,
		list:     (*client.Client).ListUpdateKeys,
		items:    func(l client.UpdateKeyList) []client.UpdateKey { return l.UpdateKeys },
		keys:     func(o client.UpdateKey) (id, name string) { return o.Id, o.Name },
		sameName: sameName,
	})}
}

type updateKeyModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Algorithm     types.String `tfsdk:"algorithm"`
	Secret        types.String `tfsdk:"secret"`
	SecretVersion types.Int64  `tfsdk:"secret_version"`
	Zones         types.Set    `tfsdk:"zones"`
	Names         types.Set    `tfsdk:"names"`
	Types         types.Set    `tfsdk:"types"`
	ZoneTransfers types.Bool   `tfsdk:"zone_transfers"`
	Takeover      types.Bool   `tfsdk:"takeover"`
}

func (r *updateKeyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_update_key"
}

func (r *updateKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A TSIG key that signs DNS updates (RFC 2136) and zone transfers, and what it may change and read.",
		Attributes: map[string]schema.Attribute{
			"id":   idAttribute("The key's ID in Cadastre, which never changes."),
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
			"zone_transfers": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Whether the key may also read its zones by zone transfer (AXFR). It then gets every record, whatever names and types it may change. The default is false."},
			"takeover":       takeoverAttribute(),
		},
	}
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

func replaceUpdateKey(api *client.Client, ctx context.Context, id string, wanted client.NewUpdateKey, editors ...client.RequestEditorFn) (*http.Response, error) {
	return api.ReplaceUpdateKey(ctx, id, client.ChangedUpdateKey{
		Name: wanted.Name, Algorithm: (*client.ChangedUpdateKeyAlgorithm)(wanted.Algorithm), Secret: &wanted.Secret,
		Zones: wanted.Zones, Names: wanted.Names, Types: wanted.Types, ZoneTransfers: wanted.ZoneTransfers,
	}, editors...)
}

func (m updateKeyModel) keys() modelKeys { return modelKeys{m.ID, m.Name, m.Takeover} }

func (m updateKeyModel) settings(ctx context.Context, diags *diag.Diagnostics) client.NewUpdateKey {
	wanted := client.NewUpdateKey{
		Name: m.Name.ValueString(), Algorithm: new(client.NewUpdateKeyAlgorithm(m.Algorithm.ValueString())), Secret: m.Secret.ValueString(),
		ZoneTransfers: m.ZoneTransfers.ValueBoolPointer(),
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

// showing forgets the secret when it is no longer the node's, so that the plan
// shows a change. The version is unknown while a plan is applied, which sends
// the secret.
func (m updateKeyModel) showing(_ context.Context, k client.UpdateKey, _ *diag.Diagnostics) updateKeyModel {
	secret := m.Secret
	if !m.SecretVersion.IsUnknown() && m.SecretVersion.ValueInt64() != k.SecretVersion {
		secret = types.StringNull()
	}
	return updateKeyModel{
		ID: types.StringValue(k.Id), Name: types.StringValue(k.Name), Algorithm: types.StringPointerValue((*string)(k.Algorithm)),
		Secret: secret, SecretVersion: types.Int64Value(k.SecretVersion),
		Zones: textSet(&k.Zones), Names: textSet(k.Names), Types: textSet(k.Types),
		ZoneTransfers: types.BoolValue(k.ZoneTransfers != nil && *k.ZoneTransfers), Takeover: m.Takeover,
	}
}
