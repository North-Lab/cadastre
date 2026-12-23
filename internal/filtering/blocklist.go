package filtering

import (
	"net/url"
	"slices"

	"github.com/North-Lab/cadastre/internal/objects"
	"github.com/North-Lab/cadastre/internal/owners"
)

// Blocklist is a subscription as it was written. What the list has is not in the
// replicated state, because each node downloads it for itself (ADR 0003).
type Blocklist struct {
	ID    string       `json:"id"`
	Name  string       `json:"name"`
	URL   string       `json:"url"`
	Owner owners.Owner `json:"owner,omitzero"`
}

func (Blocklist) Kind() string                    { return "blocklist" }
func (b Blocklist) Keys() (id, name string)       { return b.ID, b.Name }
func (b Blocklist) OwnedBy() owners.Owner         { return b.Owner }
func (b Blocklist) SameSettings(o Blocklist) bool { return b.URL == o.URL }

func (b Blocklist) WithOwner(owner owners.Owner) Blocklist {
	b.Owner = owner
	return b
}

func (b Blocklist) Check() error {
	if err := objects.CheckName("a blocklist", b.Name); err != nil {
		return err
	}
	address, err := url.Parse(b.URL)
	switch {
	case err != nil, address.Scheme != "https" && address.Scheme != "http", address.Hostname() == "":
		return invalid("url", "it is not a full address, such as https://lists.example.com/ads.txt")
	case address.User != nil:
		return invalid("url", "it has a user name or a password, which everyone who may read the settings would see")
	}
	return nil
}

// Subscriptions returns every blocklist, and a channel that closes when they may
// have changed.
func (s *Store) Subscriptions() ([]Blocklist, <-chan struct{}) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.held.blocklists), s.changed
}

func (s *Store) Blocklists() []Blocklist { return slices.Clone(s.read().blocklists) }

func (s *Store) Blocklist(id string) (Blocklist, error) { return s.read().blocklists.Get(id) }
