package filtering

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/addresses"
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
	block, allow domains
}

// domains holds the Keys of domains, each of which covers every name below it.
type domains map[wire.Name]bool

// Judge says whether the policy has an entry for a name. Any allow entry wins
// over any block entry, even over a more specific one.
func (r *Rules) Judge(name wire.Name) Verdict {
	switch key := name.Key(); {
	case r.allow.cover(key):
		return Allowed
	case r.block.cover(key):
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

func (d domains) cover(key wire.Name) bool {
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

type clientRules struct {
	// ranges has the most specific first.
	ranges   []rangeRules
	fallback *Rules
}

type rangeRules struct {
	addresses netip.Prefix
	rules     *Rules
}

func (c clientRules) of(client netip.Addr) *Rules {
	client = addresses.OfClient(client)
	for _, r := range c.ranges {
		if r.addresses.Contains(client) {
			return r.rules
		}
	}
	return c.fallback
}

// compile also checks what the objects say about each other.
func (o objects) compile() (clientRules, error) {
	noRules := &Rules{}
	policies := map[string]*Rules{"": noRules}
	for _, p := range o.policies {
		rules, err := p.compile()
		if err != nil {
			return clientRules{}, err
		}
		policies[p.ID] = rules
	}
	compiled := clientRules{fallback: noRules}
	if o.fallback != nil {
		if _, err := o.policies.find(o.fallback.PolicyID); err != nil {
			return clientRules{}, invalid("filtering_policy_id", err.Error())
		}
		compiled.fallback = policies[o.fallback.PolicyID]
	}
	groupOf := map[netip.Prefix]string{}
	for _, g := range o.groups {
		if policies[g.PolicyID] == nil {
			_, err := o.policies.find(g.PolicyID)
			return clientRules{}, invalid("filtering_policy_id", err.Error())
		}
		ranges, err := o.rangesOf(g)
		if err != nil {
			return clientRules{}, err
		}
		for _, r := range ranges {
			if other, taken := groupOf[r]; taken && other != g.Name {
				return clientRules{}, conflict("", fmt.Sprintf("the client groups %q and %q both have the range %s, so its clients would have two policies", other, g.Name, r))
			}
			groupOf[r] = g.Name
			compiled.ranges = append(compiled.ranges, rangeRules{r, policies[g.PolicyID]})
		}
	}
	slices.SortStableFunc(compiled.ranges, func(a, b rangeRules) int { return cmp.Compare(b.addresses.Bits(), a.addresses.Bits()) })
	return compiled, nil
}

// rangesOf returns the group's own ranges and those of its networks.
func (o objects) rangesOf(g ClientGroup) ([]netip.Prefix, error) {
	ranges, _, err := addresses.ParseRanges(g.AddressRanges)
	if err != nil {
		return nil, err
	}
	for i, id := range g.NetworkIDs {
		n, err := o.networks.get(id)
		if err != nil {
			return nil, invalid(fmt.Sprintf("network_ids[%d]", i), err.Error())
		}
		parsed, err := addresses.ParseRange(n.AddressRange)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, parsed)
	}
	return ranges, nil
}

func (p Policy) compile() (*Rules, error) {
	block, blockErr := parseEntries("block", p.Block)
	allow, allowErr := parseEntries("allow", p.Allow)
	return &Rules{Answer: p.BlockedAnswer, block: block, allow: allow}, cmp.Or(blockErr, allowErr)
}

func parseEntries(field string, texts []string) (domains, error) {
	entries := make(domains, len(texts))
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
