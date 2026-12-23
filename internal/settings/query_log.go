package settings

import "github.com/North-Lab/cadastre/internal/owners"

// QueryLogID is the ID of the only setting for the query log there is.
const QueryLogID = "query-log"

// QueryLog is whether every node logs each query. It is off by default, because
// it shows who looks at what.
type QueryLog struct {
	Enabled bool `json:"enabled"`
	// Owner is zero while the default applies, which anyone may replace.
	Owner owners.Owner `json:"owner,omitzero"`
}

func defaultQueryLog() QueryLog { return QueryLog{} }

func (l QueryLog) owner() owners.Owner { return l.Owner }

func (l QueryLog) ownedBy(owner owners.Owner) QueryLog {
	l.Owner = owner
	return l
}

// Check finds nothing, because both values are valid.
func (l QueryLog) Check() error { return nil }

func (s *Store) QueryLog() QueryLog {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryLog.get()
}
