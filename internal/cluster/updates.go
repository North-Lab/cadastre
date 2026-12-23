package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// ErrWrongKey means that the operator's encryption key is not the one that the
// secrets on disk were encrypted with.
var ErrWrongKey = sealed.ErrWrongKey

const updateKeySecret = "update-key-secret"

// signedUpdate is an update in the log, with the signature that it came with.
type signedUpdate struct {
	KeyID string `json:"key_id"`
	// SecretVersion tells which of the key's secrets the signature was checked with.
	SecretVersion int64  `json:"secret_version"`
	Signature     string `json:"signature"`
	// Received and ValidUntil are Unix times. The first is by the clock of the
	// node that got the update.
	Received   int64 `json:"received"`
	ValidUntil int64 `json:"valid_until"`
	zones.Update
}

func (u signedUpdate) check() error {
	if u.KeyID == "" || u.Signature == "" {
		return errors.New("the update has no key or no signature")
	}
	return u.Update.Check()
}

// UpdateKeys returns the update keys as this node knows them.
func (n *Node) UpdateKeys() (updatekeys.Reader, error) {
	if err := n.checkLoaded(); err != nil {
		return nil, err
	}
	return n.state.updateKeys, nil
}

// ChangeUpdateKeys does for the update keys what ChangeZones does for the zones.
// It encrypts the secret, which is in base64. An empty one keeps the secret that
// the key has.
func (n *Node) ChangeUpdateKeys(writer owners.Owner, change updatekeys.Change, secret string) (updatekeys.Change, error) {
	if change.Key != nil && (change.Operation == updatekeys.CreateKey || secret != "") {
		key := *change.Key
		var err error
		if key.SealedSecret, err = n.sealFor(key, secret); err != nil {
			return updatekeys.Change{}, err
		}
		change.Key = &key
	}
	if err := change.Check(); err != nil {
		return updatekeys.Change{}, err
	}
	return apply[updatekeys.Change](n, logEntry{Writer: writer, UpdateKeys: &change})
}

// sealFor encrypts a secret for the key that is wanted. If a key that exists has
// that secret already, it returns the same text as before, because the state can
// then tell that nothing changes without decrypting anything.
func (n *Node) sealFor(wanted updatekeys.Key, secret string) (string, error) {
	plain, err := updatekeys.ReadSecret(secret)
	if err != nil {
		return "", err
	}
	store, err := n.UpdateKeys()
	if err != nil {
		return "", err
	}
	for _, existing := range store.Keys() {
		if existing.ID != wanted.ID && existing.Identity() != wanted.Identity() {
			continue
		}
		if held, err := n.secretOf(existing); err == nil && bytes.Equal(held, plain) {
			return existing.SealedSecret, nil
		}
	}
	return n.secrets.Seal(updateKeySecret, plain), nil
}

// UpdateKey returns the update key with that name, ready to check a signature.
func (n *Node) UpdateKey(name wire.Name) (wire.Key, error) {
	store, err := n.UpdateKeys()
	if err != nil {
		return wire.Key{}, err
	}
	found, err := store.Named(name)
	if err != nil {
		return wire.Key{}, err
	}
	secret, err := n.secretOf(found)
	return wire.Key{ID: found.ID, Version: found.SecretVersion, Algorithm: found.Algorithm, Secret: secret}, err
}

func (n *Node) secretOf(key updatekeys.Key) ([]byte, error) {
	secret, err := n.secrets.Open(updateKeySecret, key.SealedSecret)
	if err != nil {
		return nil, fmt.Errorf("the secret of the update key %q: %w", key.Name, err)
	}
	return secret, nil
}

// checkSecrets finds a secret that this node cannot decrypt.
func (n *Node) checkSecrets() error {
	for _, key := range n.state.updateKeys.Keys() {
		if _, err := n.secretOf(key); err != nil {
			return err
		}
	}
	return nil
}

var replayed = zones.Outcome{Code: wire.BadTime, Reason: "the same message came before", IsRepeatable: true}

// Update makes a DNS update that has a good signature. The outcome says whether
// it was refused. An error means that the cluster cannot take it now.
func (n *Node) Update(from wire.Update) (zones.Outcome, error) {
	store, err := n.UpdateKeys()
	if err != nil {
		return zones.Outcome{}, err
	}
	// A replay must not reach the log, because anyone who saw the message can send it.
	if store.WasUsed(from.Signature) {
		return replayed, nil
	}
	key, err := store.Key(from.Key.ID)
	if err != nil {
		return zones.Outcome{Code: wire.BadKey, Reason: err.Error(), IsRepeatable: true}, nil
	}
	update, refusal := zones.NewUpdate(from, NewID)
	if refusal != nil {
		// A replay can never succeed, so its signature need not be stored.
		refusal.IsRepeatable = true
		return *refusal, nil
	}
	signed := signedUpdate{
		KeyID: key.ID, SecretVersion: from.Key.Version, Signature: from.Signature,
		Received: time.Now().Unix(), ValidUntil: from.ValidUntil.Unix(), Update: update,
	}
	if err := signed.check(); err != nil {
		return zones.Outcome{}, err
	}
	return apply[zones.Outcome](n, logEntry{Update: &signed})
}
