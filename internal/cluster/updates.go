package cluster

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/North-Lab/cadastre/internal/audit"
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

func (signedUpdate) Action() string { return updateAction }

func (u signedUpdate) Check() error {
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
func (n *Node) ChangeUpdateKeys(origin audit.Origin, change updatekeys.Change, secret string) (updatekeys.Change, error) {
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
	return apply[updatekeys.Change](n, logEntry{Origin: origin, UpdateKeys: &change})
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
	return secretOf(key, n.secrets)
}

func secretOf(key updatekeys.Key, secrets *sealed.Box) ([]byte, error) {
	secret, err := secrets.Open(updateKeySecret, key.SealedSecret)
	if err != nil {
		return nil, fmt.Errorf("the secret of the update key %q: %w", key.Name, err)
	}
	return secret, nil
}

// checkSecrets finds a secret in the state that cannot be decrypted.
func (s *replicatedState) checkSecrets(secrets *sealed.Box) error {
	if authority := s.nodes.Roster().Authority; authority.SealedKey != "" {
		if _, err := authorityKey(authority, secrets); err != nil {
			return err
		}
	}
	for _, key := range s.updateKeys.Keys() {
		if _, err := secretOf(key, secrets); err != nil {
			return err
		}
	}
	return nil
}

// UpdateOutcome is what became of an update that a node got.
type UpdateOutcome struct {
	zones.Outcome
	// IsRepeatable means that anyone who saw the message can cause this refusal
	// again and again, by sending a copy.
	IsRepeatable bool
}

var replayed = zones.Outcome{Code: wire.BadTime, Reason: "the same message came before"}

// Update makes a DNS update that has a good signature. The outcome says whether
// it was refused. An error means that the cluster cannot take it now.
func (n *Node) Update(from wire.Update) (UpdateOutcome, error) {
	signed, refusal, err := n.newSignedUpdate(from)
	if err != nil {
		return UpdateOutcome{}, err
	}
	if refusal != nil {
		return UpdateOutcome{*refusal, true}, nil
	}
	outcome, err := apply[zones.Outcome](n, logEntry{
		Origin: audit.Origin{Route: audit.DNSUpdate, Client: from.Client.Unmap().String()}, Update: &signed,
	})
	// Several copies can reach the log before the first one is applied.
	return UpdateOutcome{outcome, outcome == replayed}, err
}

// newSignedUpdate returns the update as it goes into the log, or why it must not
// get there.
func (n *Node) newSignedUpdate(from wire.Update) (signedUpdate, *zones.Outcome, error) {
	store, err := n.UpdateKeys()
	if err != nil {
		return signedUpdate{}, nil, err
	}
	// Anyone who saw the message can send it again, and so could fill the log.
	if store.WasUsed(from.Signature) {
		return signedUpdate{}, &replayed, nil
	}
	key, err := store.Key(from.Key.ID)
	if err != nil {
		return signedUpdate{}, &zones.Outcome{Code: wire.BadKey, Reason: err.Error()}, nil
	}
	// A copy of an update that is refused here can never succeed, so its
	// signature need not be stored.
	update, refusal := zones.NewUpdate(from, NewID)
	if refusal != nil {
		return signedUpdate{}, refusal, nil
	}
	signed := signedUpdate{
		KeyID: key.ID, SecretVersion: from.Key.Version, Signature: from.Signature,
		Received: n.now().Unix(), ValidUntil: from.ValidUntil.Unix(), Update: update,
	}
	return signed, nil, signed.Check()
}
