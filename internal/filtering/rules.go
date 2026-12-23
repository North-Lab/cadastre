package filtering

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/wire"
)

// Verdict is what a policy says about one name.
type Verdict int

const (
	Unlisted Verdict = iota
	Blocked
	Allowed
)

// Rules is a policy in the form that answers queries.
type Rules struct {
	Answer       BlockedAnswer
	block, allow Domains
	// blocklists has the IDs of those that the policy uses.
	blocklists []string
}

// Domains holds the Keys of domains, each of which covers every name below it.
type Domains map[wire.Name]bool

// Downloads has what this node downloaded for each blocklist, which can be nothing.
type Downloads interface {
	Domains(blocklistID string) Domains
}

// Judge says whether the policy has an entry for a name. Any allow entry wins
// over any block entry, even over a more specific one.
func (r *Rules) Judge(name wire.Name, downloads Downloads) Verdict {
	switch key := name.Key(); {
	case r.allow.Cover(key):
		return Allowed
	case r.block.Cover(key), slices.ContainsFunc(r.blocklists, func(id string) bool { return downloads.Domains(id).Cover(key) }):
		return Blocked
	default:
		return Unlisted
	}
}

// AllowsBelow reports whether there is an allow entry for a name below this one.
func (r *Rules) AllowsBelow(name wire.Name) bool {
	key := name.Key()
	for allowed := range r.allow {
		if labels, in := allowed.LabelsBelow(key); in && len(labels) > 0 {
			return true
		}
	}
	return false
}

// Cover reports whether the domains have a name, given as its Key, or one above it.
func (d Domains) Cover(key wire.Name) bool {
	if len(d) == 0 {
		return false
	}
	for name, ok := key, true; ok; name, ok = name.Parent() {
		if d[name] {
			return true
		}
	}
	return false
}

// compile also checks that the default policy and the blocklists exist.
func (s state) compile() (map[string]*Rules, error) {
	compiled := map[string]*Rules{}
	for _, p := range s.policies {
		rules, err := p.compile()
		if err != nil {
			return nil, err
		}
		for i, id := range p.BlocklistIDs {
			if _, err := s.blocklists.Get(id); err != nil {
				return nil, invalid(fmt.Sprintf("blocklist_ids[%d]", i), err.Error())
			}
		}
		compiled[p.ID] = rules
	}
	if s.fallback != nil {
		if _, err := s.policies.Get(s.fallback.PolicyID); err != nil {
			return nil, asField(err)
		}
	}
	return compiled, nil
}

func (p Policy) compile() (*Rules, error) {
	block, blockErr := parseEntries("block", p.Block)
	allow, allowErr := parseEntries("allow", p.Allow)
	return &Rules{Answer: p.BlockedAnswer, block: block, allow: allow, blocklists: p.BlocklistIDs}, cmp.Or(blockErr, allowErr)
}

func parseEntries(field string, texts []string) (Domains, error) {
	entries := make(Domains, len(texts))
	for i, text := range texts {
		name, err := wire.ParseName(text)
		key := name.Key()
		if err == nil {
			err = checkWildcard(text, name)
		}
		if err == nil && entries[key] {
			err = errors.New(text + " is there more than once")
		}
		if err != nil {
			return nil, invalid(fmt.Sprintf("%s[%d]", field, i), err.Error())
		}
		entries[key] = true
	}
	return entries, nil
}

func checkWildcard(text string, name wire.Name) error {
	const rule = "an entry covers a domain and everything below it"
	below, isFirst := strings.CutPrefix(text, "*.")
	switch {
	case !slices.Contains(strings.Split(string(name), "."), "*"):
		return nil
	case name == "*.":
		return errors.New(rule + ", so write . to cover every name")
	case isFirst:
		return fmt.Errorf("%s, so write %s in place of %s", rule, below, text)
	default:
		return fmt.Errorf("%s, and cannot have a wildcard as %s does", rule, text)
	}
}
