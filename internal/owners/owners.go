// Package owners says who may change an object of the replicated state.
package owners

import (
	"fmt"

	"github.com/North-Lab/cadastre/internal/problem"
)

// Kind is an open set. A node must load and show an owner whose kind it does
// not know, so nothing may refuse one (ADR 0013).
type Kind string

const (
	EmergencyAdmin Kind = "emergency-admin"
	APIToken       Kind = "api-token"
	UpdateKey      Kind = "update-key"
	Person         Kind = "person"
	// JoinToken is the writer of a node that joined, by the ID of its token.
	JoinToken Kind = "join-token"
	// Node is the writer of what a node does by itself.
	Node Kind = "node"
)

// Owner is stored with every object, and with every change as its writer. The
// zero Owner stands for the time before Cadastre recorded owners.
type Owner struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// OfPerson names someone by the issuer of their identity provider and its stable
// subject for them. An issuer cannot have a "#", so the first one ends it, and no
// two people have the same name.
func OfPerson(issuer, subject string) Owner {
	return Owner{Kind: Person, Name: issuer + "#" + subject}
}

func (o Owner) String() string {
	switch o.Kind {
	case EmergencyAdmin:
		return "the emergency admin"
	case APIToken:
		return fmt.Sprintf("the API token %q", o.Name)
	case UpdateKey:
		return fmt.Sprintf("the update key %q", o.Name)
	case "":
		return "nobody yet"
	default:
		return fmt.Sprintf("the %s %q", o.Kind, o.Name)
	}
}

// Check refuses a change by anyone but the owner. The object is named as in
// "the zone".
func (o Owner) Check(object string, writer Owner) error {
	if o == writer {
		return nil
	}
	return Refuse(Refusal{problem.NotOwner, []Owner{o}},
		fmt.Sprintf("%s belongs to %s; only its owner can change or delete it, so take it over first", object, o))
}
