package nodes_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

type cluster struct {
	*nodes.Store
	t           *testing.T
	certificate []byte
}

var start = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func newCluster(t *testing.T, reads nodes.Reads) cluster {
	t.Helper()
	certificate, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	c := cluster{nodes.NewStore(), t, certificate}
	c.must(nodes.Change{Operation: nodes.CreateAuthority, Authority: &nodes.Authority{Certificate: certificate, SealedKey: "s"}, Node: &nodes.Node{ID: "node-1", Reads: reads}})
	return c
}

func (c cluster) must(change nodes.Change) nodes.Change {
	c.t.Helper()
	applied, err := c.Apply(replicated.Entry{Term: 1, Time: start}, change)
	if err != nil {
		c.t.Fatal(err)
	}
	return applied
}

func (c cluster) join(id string, reads nodes.Reads) (nodes.Change, error) {
	c.t.Helper()
	value := nodes.NewTokenValue(c.certificate)
	c.must(nodes.Change{Operation: nodes.CreateJoinToken, Token: &nodes.JoinToken{ID: id, Hash: access.Hash(value), ExpiresAt: start.Add(time.Hour)}})
	return c.Apply(replicated.Entry{Term: 1, Time: start}, nodes.Change{Operation: nodes.JoinNode, Node: &nodes.Node{ID: id, Reads: reads}, Token: &nodes.JoinToken{Hash: access.Hash(value)}})
}

func (c cluster) say(node nodes.Node) error {
	_, err := c.Apply(replicated.Entry{Term: 1, Time: start}, nodes.Change{Operation: nodes.SayVersion, Node: &node})
	return err
}

func (c cluster) start(number int) error {
	_, err := c.Apply(replicated.Entry{Term: 1, Time: start}, nodes.Change{Operation: nodes.StartFormat, Format: &nodes.Format{Number: number, Snapshot: "before.snapshot", NodeID: "node-1"}})
	return err
}

func (c cluster) named(id string) nodes.Node {
	node, _ := c.Roster().Named(id)
	return node
}

func requireRefusal(t *testing.T, what string, err error, kind problem.Type, texts ...string) {
	t.Helper()
	var refusal *problem.Problem
	if !errors.As(err, &refusal) || refusal.Type != kind {
		t.Errorf("%s gives %v, want a refusal of the type %q", what, err, kind)
		return
	}
	for _, text := range texts {
		if !strings.Contains(refusal.Reason, text) {
			t.Errorf("%s: %q does not say %q", what, refusal.Reason, text)
		}
	}
}

func TestFormatStartsOnceEveryNodeOnTheRosterCanReadIt(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nodes.Reads{Format: 2, Count: 1})
	joined, err := c.join("node-2", nodes.Reads{Format: 1, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, "a start while node-2 reads only format 1", c.start(2), "", "node-2")
	node := nodes.Node{ID: "node-2", Number: joined.Node.Number, Reads: nodes.Reads{Format: 2, Count: 2}}
	if err := c.say(node); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, "a start of a later format", c.start(3), "")
	if got := c.Format().Number; got != 1 {
		t.Fatalf("the cluster uses format %d before one has started", got)
	}
	if err := c.start(2); err != nil {
		t.Fatal(err)
	}
	if got := c.Format(); got.Number != 2 || got.Snapshot != "before.snapshot" || got.NodeID != "node-1" {
		t.Errorf("the cluster uses %+v", got)
	}
	requireRefusal(t, "a second start", c.start(2), "")
}

func TestOnlyTheLatestWordOfANodeCounts(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nodes.Reads{Format: 1, Count: 1})
	joined, err := c.join("node-2", nodes.Reads{Format: 1, Count: 3})
	if err != nil {
		t.Fatal(err)
	}
	node := *joined.Node
	for name, late := range map[string]struct {
		nodes.Node
		refusal problem.Type
	}{
		"an older word":              {nodes.Node{ID: "node-2", Number: node.Number, Reads: nodes.Reads{Format: 2, Count: 2}}, problem.OldCount},
		"the same number":            {nodes.Node{ID: "node-2", Number: node.Number, Reads: nodes.Reads{Format: 2, Count: 3}}, problem.OldCount},
		"a node that joined earlier": {nodes.Node{ID: "node-2", Number: node.Number - 1, Reads: nodes.Reads{Format: 2, Count: 4}}, ""},
		"another node":               {nodes.Node{ID: "node-1", Number: node.Number, Reads: nodes.Reads{Format: 2, Count: 4}}, ""},
	} {
		requireRefusal(t, name, c.say(late.Node), late.refusal)
		if got := c.named("node-2").Reads; got != (nodes.Reads{Format: 1, Count: 3}) {
			t.Errorf("after %s, node-2 reads %+v", name, got)
		}
	}
}

func TestNodeOfTheWrongVersionIsRefused(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nodes.Reads{Format: 2, Count: 1})
	_, err := c.join("newer", nodes.Reads{Format: 3, Count: 1})
	requireRefusal(t, "joining with a version that is too new", err, problem.WrongFormat, "is too new", "format 1", "2 or 3", "snapshots.directory")
	if err := c.start(2); err != nil {
		t.Fatal(err)
	}
	_, err = c.join("older", nodes.Reads{Format: 1, Count: 1})
	requireRefusal(t, "joining with a version that is too old", err, problem.WrongFormat, "is too old", "format 2", "up to 1", "before.snapshot", "node-1")
	if tokens := c.JoinTokens(start); len(tokens) != 2 {
		t.Errorf("the refused nodes left %d tokens, want both", len(tokens))
	}
	_, err = c.join("silent", nodes.Reads{})
	requireRefusal(t, "joining without a word about the version", err, problem.WrongFormat)
	first := c.named("node-1")
	first.Reads = nodes.Reads{Format: 1, Count: 2}
	requireRefusal(t, "going back after the start", c.say(first), problem.WrongFormat, "before.snapshot")
}
