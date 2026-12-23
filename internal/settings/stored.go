package settings

import (
	"encoding/json"

	"github.com/North-Lab/cadastre/internal/wire"
)

type storedUpstream struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Address          json.RawMessage `json:"address"`
	MixWithEncrypted bool            `json:"mix_with_encrypted,omitempty"`
}

type encryptedAddress struct {
	Server   string        `json:"server"`
	Protocol wire.Protocol `json:"protocol"`
	TLSName  string        `json:"tls_name"`
	Path     string        `json:"path,omitempty"`
}

// MarshalJSON writes the address of a plain upstream as text and that of any
// other as an object. The versions that only knew plain DNS expect text, so
// they stop there instead of asking an encrypted upstream over plain DNS.
func (u Upstream) MarshalJSON() ([]byte, error) {
	var address any = u.Address
	if u.protocol() != wire.Plain {
		address = encryptedAddress{u.Address, u.Protocol, u.TLSName, u.Path}
	}
	raw, err := json.Marshal(address)
	if err != nil {
		return nil, err
	}
	return json.Marshal(storedUpstream{u.ID, u.Name, raw, u.MixWithEncrypted})
}

func (u *Upstream) UnmarshalJSON(data []byte) error {
	var stored storedUpstream
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*u = Upstream{ID: stored.ID, Name: stored.Name, Protocol: wire.Plain, MixWithEncrypted: stored.MixWithEncrypted}
	if len(stored.Address) == 0 {
		return nil
	}
	if stored.Address[0] != '{' {
		return json.Unmarshal(stored.Address, &u.Address)
	}
	var address encryptedAddress
	if err := json.Unmarshal(stored.Address, &address); err != nil {
		return err
	}
	u.Address, u.Protocol, u.TLSName, u.Path = address.Server, address.Protocol, address.TLSName, address.Path
	return nil
}
