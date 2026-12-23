package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/North-Lab/cadastre/internal/formats"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
)

const joinProof = "join-token"

// ErrNotEmpty means that the data directory already belongs to a cluster.
var ErrNotEmpty = errors.New("the data directory already holds a node; this needs an empty one")

type joinRequest struct {
	Token  string `json:"token"`
	NodeID string `json:"node_id"`
	// Proof is the token encrypted with the new node's encryption key, which shows
	// whether that is the cluster's.
	Proof string `json:"proof"`
	// Reads is what the new node can read.
	Reads nodes.Reads `json:"reads"`
}

type joinAnswer struct {
	Roster savedRoster `json:"roster"`
}

func joinTokenWriter(token nodes.JoinToken) owners.Owner {
	return owners.Owner{Kind: owners.JoinToken, Name: token.ID}
}

// JoinOptions say which node joins, and through which one.
type JoinOptions struct {
	DataDir string
	ID      string
	Secrets *sealed.Box
	// Address is that of any node of the cluster.
	Address string
	Token   string
	// Version is what the other nodes show for this one.
	Version string

	newest int
}

// Join makes an empty data directory that of a new node of an existing cluster.
// The node takes part once it is opened.
func Join(ctx context.Context, options JoinOptions) error {
	fingerprint, err := nodes.FingerprintIn(options.Token)
	if err != nil {
		return err
	}
	store, _, err := openEmpty(options.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()

	reads, err := store.ownVersion(cmp.Or(options.newest, formats.Newest), options.Version)
	if err != nil {
		return err
	}
	requester := newRequester(func(ctx context.Context, address string) (net.Conn, error) {
		return link.DialToJoin(ctx, address, fingerprint)
	})
	joined, err := post[joinAnswer](ctx, requester, options.Address, joinPath, joinRequest{
		Token: options.Token, NodeID: options.ID, Proof: options.Secrets.Seal(joinProof, []byte(options.Token)), Reads: reads,
	})
	if err != nil {
		return err
	}
	saved := joined.Roster
	if _, err := saved.forLink(options.ID, options.Secrets); err != nil {
		return err
	}
	// The node that answered may know itself by another address.
	saved.Addresses = append([]string{options.Address}, saved.Addresses...)
	if err := saved.write(store); err != nil {
		return fmt.Errorf("the cluster accepted the node, but it could not be saved; remove the node from the cluster and join again: %w", err)
	}
	return nil
}
