package nodes_test

import (
	"errors"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

func TestJoinTokenWorksUntilItsExpiryAndOnce(t *testing.T) {
	t.Parallel()
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	certificate, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	store := nodes.NewStore()
	must := func(change nodes.Change) nodes.Change {
		t.Helper()
		applied, err := store.Apply(replicated.Entry{Term: 1, Time: start}, change)
		if err != nil {
			t.Fatal(err)
		}
		return applied
	}
	must(nodes.Change{Operation: nodes.CreateAuthority, Authority: &nodes.Authority{Certificate: certificate, SealedKey: "s"}, Node: &nodes.Node{ID: "node-1"}})
	values := map[string]string{}
	for _, name := range []string{"first", "second"} {
		values[name] = nodes.NewTokenValue(certificate)
		must(nodes.Change{Operation: nodes.CreateJoinToken, Token: &nodes.JoinToken{ID: name, Hash: access.Hash(values[name]), ExpiresAt: start.Add(time.Hour)}})
	}
	join := func(token, id string, at time.Time) (nodes.Change, error) {
		return store.Apply(replicated.Entry{Term: 1, Time: at}, nodes.Change{Operation: nodes.JoinNode, Node: &nodes.Node{ID: id}, Token: &nodes.JoinToken{Hash: access.Hash(values[token])}})
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.As(err, new(*problem.Problem)) {
			t.Errorf("%s gives %v, want a refusal", what, err)
		}
	}
	joined, err := join("first", "node-2", start.Add(time.Hour-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = join("first", "node-3", start)
	refused("a used token", err)
	if _, err := store.UsableToken(values["second"], start.Add(time.Hour)); err == nil {
		t.Error("a token is usable at its expiry")
	}
	must(nodes.Change{Operation: nodes.RemoveNode, Node: &nodes.Node{ID: "node-2"}})
	again, err := join("second", "node-2", start)
	if err != nil {
		t.Fatal(err)
	}
	if again.Node.Number <= joined.Node.Number {
		t.Errorf("the node that joined again has the number %d, and had %d before", again.Node.Number, joined.Node.Number)
	}
	_, err = join("second", "node-3", start.Add(time.Hour))
	refused("an expired token", err)
}
