package test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

// requireRecordSets compares a whole zone with record sets written as
// "NAME TTL TYPE VALUE, VALUE by OWNER".
func requireRecordSets(t *testing.T, what string, node *harness.Node, zoneID string, want ...string) {
	t.Helper()
	got := []string{}
	for _, set := range listRecordSets(t, node, zoneID) {
		slices.Sort(set.Values)
		got = append(got, fmt.Sprintf("%s %d %s %s by %s", strings.TrimSuffix(set.Name, "."), set.Ttl, set.Type, strings.Join(set.Values, ", "), set.Owner.Name))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s the zone has\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func requireResolves(t *testing.T, node *harness.Node, name string, want ...string) {
	t.Helper()
	if got := resolve(t, node, name); !slices.Equal(got, want) {
		t.Errorf("%s answers %q, want %q", name, got, want)
	}
}
