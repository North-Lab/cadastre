package settings

import (
	"slices"

	"github.com/North-Lab/cadastre/internal/wire"
)

// routes says which upstreams are asked for which names. It changes only with
// the upstreams and the rules, and nothing in it is ever modified.
type routes struct {
	defaults []wire.NamedServer
	// byDomain has a route for each rule, by the Key of its domain.
	byDomain map[wire.Name][]wire.NamedServer
	all      []wire.NamedServer
}

// Route returns the domain of the most specific rule that covers a name, and its
// upstreams in their order. Without a rule the domain is empty, and the upstreams
// are the default ones.
func (s *Store) Route(name wire.Name) (domain wire.Name, servers []wire.NamedServer) {
	s.mu.RLock()
	r := s.routes
	s.mu.RUnlock()
	if len(r.byDomain) > 0 {
		for domain, ok := name.Key(), true; ok; domain, ok = domain.Parent() {
			if servers, ok := r.byDomain[domain]; ok {
				return domain, servers
			}
		}
	}
	return "", r.defaults
}

// HasRuleIn reports whether there is a rule for a name or for one below it.
func (s *Store) HasRuleIn(name wire.Name) bool {
	s.mu.RLock()
	r := s.routes
	s.mu.RUnlock()
	key := name.Key()
	for domain := range r.byDomain {
		if _, in := domain.LabelsBelow(key); in {
			return true
		}
	}
	return false
}

// Servers returns every upstream that is asked for some name.
func (s *Store) Servers() []wire.NamedServer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routes.all
}

func (s *Store) setRoutes() {
	r := routes{defaults: defaultServers(s.upstreams), byDomain: map[wire.Name][]wire.NamedServer{}}
	r.all = slices.Clone(r.defaults)
	for _, rule := range s.rules {
		servers := serversOf(s.upstreams, func(u Upstream) bool { return slices.Contains(rule.UpstreamIDs, u.ID) })
		r.byDomain[rule.key()] = servers
		for _, server := range servers {
			if !slices.Contains(r.all, server) {
				r.all = append(r.all, server)
			}
		}
	}
	s.routes = r
}

// defaultServers leaves plain upstreams out while there is an encrypted default
// one, unless they say that they may be mixed (ADR 0009). A rule names its
// upstreams explicitly, so this does not concern those.
func defaultServers(upstreams []Upstream) []wire.NamedServer {
	encrypted := slices.ContainsFunc(upstreams, func(u Upstream) bool { return !u.OnlyForRules && u.Protocol != wire.Plain })
	return serversOf(upstreams, func(u Upstream) bool {
		return !u.OnlyForRules && (!encrypted || u.Protocol != wire.Plain || u.MixWithEncrypted)
	})
}

func serversOf(upstreams []Upstream, isWanted func(Upstream) bool) []wire.NamedServer {
	servers := make([]wire.NamedServer, 0, len(upstreams))
	for _, u := range upstreams {
		if isWanted(u) {
			server, _ := u.server()
			servers = append(servers, wire.NamedServer{Name: u.Name, Server: server})
		}
	}
	return servers
}
