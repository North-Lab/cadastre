package settings

import (
	"slices"

	"github.com/North-Lab/cadastre/internal/wire"
)

// routes says which upstreams are asked for which names. It changes only with
// the upstreams and the rules, and nothing in it is ever modified.
type routes struct {
	defaults []wire.Server
	// byDomain has the servers of each rule, by the Key of its domain.
	byDomain map[wire.Name][]wire.Server
	all      []wire.Server
}

// Route returns the upstreams to ask for a name, in their order, and the domain
// of the most specific rule that covers it. Without a rule the domain is empty,
// and the upstreams are the default ones.
func (s *Store) Route(name wire.Name) (domain wire.Name, servers []wire.Server) {
	s.mu.RLock()
	r := s.routes
	s.mu.RUnlock()
	if len(r.byDomain) > 0 {
		for domain, ok := name.Key(), true; ok; domain, ok = domain.Parent() {
			if servers := r.byDomain[domain]; servers != nil {
				return domain, servers
			}
		}
	}
	return "", r.defaults
}

// Servers returns every upstream that is asked for some name.
func (s *Store) Servers() []wire.Server {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routes.all
}

func (s *Store) setRoutes() {
	r := routes{defaults: defaultServers(s.upstreams), byDomain: map[wire.Name][]wire.Server{}}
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
func defaultServers(upstreams []Upstream) []wire.Server {
	encrypted := slices.ContainsFunc(upstreams, func(u Upstream) bool { return !u.OnlyForRules && u.Protocol != wire.Plain })
	return serversOf(upstreams, func(u Upstream) bool {
		return !u.OnlyForRules && (!encrypted || u.Protocol != wire.Plain || u.MixWithEncrypted)
	})
}

func serversOf(upstreams []Upstream, isWanted func(Upstream) bool) []wire.Server {
	servers := make([]wire.Server, 0, len(upstreams))
	for _, u := range upstreams {
		if isWanted(u) {
			server, _ := u.server()
			servers = append(servers, server)
		}
	}
	return servers
}
