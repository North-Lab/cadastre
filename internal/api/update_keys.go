package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

const updateKeysTag = "Update keys"

// UpdateKeySettings has only what a read shows, so not the secret.
type UpdateKeySettings struct {
	Name      string   `json:"name" minLength:"1" example:"external-dns" doc:"The name that DNS software sends with a signature: letters, digits, hyphens and underscores, with dots between them. Case and a trailing dot do not matter. No other update key has it."`
	Algorithm string   `json:"algorithm" required:"false" enum:"hmac-sha256,hmac-sha384,hmac-sha512" default:"hmac-sha256" doc:"How the key signs. A message signed in another way is refused."`
	Zones     []string `json:"zones" minItems:"1" nullable:"false" example:"[\"home.example\"]" doc:"The names of the zones that the key may change. They need not exist yet."`
	Names     []string `json:"names,omitempty" required:"false" minItems:"1" nullable:"false" example:"[\"*.apps.home.example\"]" doc:"The full names that the key may change. A first label of * stands for every name below the rest, at any depth. Without this list, the key may change every name in its zones."`
	Types     []string `json:"types,omitempty" required:"false" minItems:"1" nullable:"false" example:"[\"A\",\"TXT\"]" doc:"The record types that the key may change. Without this list, it may change every type."`
}

type NewUpdateKey struct {
	UpdateKeySettings
	Secret string `json:"secret" doc:"The secret, in base64, of at least 16 bytes. No request shows it again."`
}

type ChangedUpdateKey struct {
	UpdateKeySettings
	Secret string `json:"secret,omitempty" required:"false" doc:"A new secret, in base64, of at least 16 bytes. Without it, the key keeps its secret."`
}

type UpdateKey struct {
	ID string `json:"id" doc:"Never changes."`
	UpdateKeySettings
	SecretVersion int64  `json:"secret_version" doc:"Increases when the secret changes, which nothing else shows."`
	Owner         *Owner `json:"owner,omitempty" doc:"Who created the update key or took it over. Nobody else can change or delete it."`
}

type UpdateKeyList struct {
	UpdateKeys []UpdateKey `json:"update_keys" nullable:"false"`
}

type UpdateKeyPath struct {
	UpdateKeyID string `path:"update_key_id"`
}

func registerUpdateKeys(api huma.API, node *cluster.Node) {
	const (
		keysURL     = "/v1/update-keys"
		keyURL      = keysURL + "/{update_key_id}"
		takeoverURL = keyURL + "/takeover"
	)
	operation := func(id, method, path, summary string, statuses ...int) huma.Operation {
		return newOperation(id, method, path, summary, updateKeysTag, statuses...)
	}

	registerProtected(api, operation("list-update-keys", http.MethodGet, keysURL, "Every update key"),
		func(context.Context, *struct{}) (*body[UpdateKeyList], error) {
			store, err := node.UpdateKeys()
			if err != nil {
				return nil, toHTTP(err)
			}
			list := UpdateKeyList{UpdateKeys: []UpdateKey{}}
			for _, k := range store.Keys() {
				list.UpdateKeys = append(list.UpdateKeys, fromUpdateKey(k))
			}
			return &body[UpdateKeyList]{list}, nil
		})

	registerProtected(api, creation[UpdateKey](api, operation("create-update-key", http.MethodPost, keysURL, "Create an update key", http.StatusConflict)),
		func(ctx context.Context, in *body[NewUpdateKey]) (*created[UpdateKey], error) {
			id := cluster.NewID()
			key, err := changeUpdateKey(ctx, node, updatekeys.CreateKey, id, in.Body.UpdateKeySettings, in.Body.Secret)
			if err != nil {
				return nil, err
			}
			return &created[UpdateKey]{creationStatus(id, key.Body.ID), key.Body}, nil
		})

	registerProtected(api, operation("get-update-key", http.MethodGet, keyURL, "One update key", http.StatusNotFound),
		func(_ context.Context, in *UpdateKeyPath) (*body[UpdateKey], error) {
			store, err := node.UpdateKeys()
			if err != nil {
				return nil, toHTTP(err)
			}
			k, err := store.Key(in.UpdateKeyID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[UpdateKey]{fromUpdateKey(k)}, nil
		})

	registerProtected(api, described(operation("replace-update-key", http.MethodPut, keyURL, "Replace an update key's settings", http.StatusNotFound, http.StatusConflict),
		"A key with a new name keeps what it owns."),
		func(ctx context.Context, in *struct {
			UpdateKeyPath
			Body ChangedUpdateKey
		}) (*body[UpdateKey], error) {
			return changeUpdateKey(ctx, node, updatekeys.ReplaceKey, in.UpdateKeyID, in.Body.UpdateKeySettings, in.Body.Secret)
		})

	registerProtected(api, described(operation("delete-update-key", http.MethodDelete, keyURL, "Delete an update key", http.StatusNotFound, http.StatusConflict),
		"The key stops working at once. What it made stays, and a new key of the same name owns that."),
		func(ctx context.Context, in *UpdateKeyPath) (*struct{}, error) {
			_, err := node.ChangeUpdateKeys(writerOf(ctx), updatekeys.Change{Operation: updatekeys.DeleteKey, Key: &updatekeys.Key{ID: in.UpdateKeyID}}, "")
			return nil, toHTTP(err)
		})

	registerProtected(api, described(operation("take-over-update-key", http.MethodPost, takeoverURL, "Become an update key's owner", http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *UpdateKeyPath) (*body[UpdateKey], error) {
			applied, err := node.ChangeUpdateKeys(writerOf(ctx), updatekeys.Change{Operation: updatekeys.TakeOverKey, Key: &updatekeys.Key{ID: in.UpdateKeyID}}, "")
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[UpdateKey]{fromUpdateKey(*applied.Key)}, nil
		})
}

func changeUpdateKey(ctx context.Context, node *cluster.Node, operation updatekeys.Operation, id string, wanted UpdateKeySettings, secret string) (*body[UpdateKey], error) {
	applied, err := node.ChangeUpdateKeys(writerOf(ctx), updatekeys.Change{Operation: operation, Key: &updatekeys.Key{
		ID: id, Name: wanted.Name, Algorithm: wire.Algorithm(wanted.Algorithm), Zones: wanted.Zones, Names: wanted.Names, Types: wanted.Types,
	}}, secret)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[UpdateKey]{fromUpdateKey(*applied.Key)}, nil
}

func fromUpdateKey(k updatekeys.Key) UpdateKey {
	return UpdateKey{k.ID, UpdateKeySettings{k.Name, string(k.Algorithm), k.Zones, k.Names, k.Types}, k.SecretVersion, fromOwner(k.Owner)}
}
