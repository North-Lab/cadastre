package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
)

const joinProof = "join-token"

// ErrNotEmpty means that the data directory already belongs to a cluster.
var ErrNotEmpty = errors.New("the data directory already holds a node; a node can only join with an empty one")

type joinRequest struct {
	Token  string `json:"token"`
	NodeID string `json:"node_id"`
	// Proof is the token encrypted with the new node's encryption key, which shows
	// whether that is the cluster's.
	Proof string `json:"proof"`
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
}

// Join makes an empty data directory that of a new node of an existing cluster.
// The node takes part once it is opened.
func Join(ctx context.Context, options JoinOptions) error {
	fingerprint, err := nodes.FingerprintIn(options.Token)
	if err != nil {
		return err
	}
	store, err := openStore(options.DataDir, slog.New(slog.DiscardHandler))
	if err != nil {
		return err
	}
	defer store.Close()
	snapshots, err := raft.NewFileSnapshotStoreWithLogger(options.DataDir, snapshotsRetained, nil)
	if err != nil {
		return err
	}
	exists, err := raft.HasExistingState(store, store, snapshots)
	if err != nil {
		return err
	}
	if saved, err := readRoster(store); err != nil {
		return err
	} else if exists || saved != nil {
		return ErrNotEmpty
	}

	requester := newRequester(func(ctx context.Context, address string) (net.Conn, error) {
		return link.DialToJoin(ctx, address, fingerprint)
	})
	joined, err := post[joinAnswer](ctx, requester, options.Address, joinPath, joinRequest{
		Token: options.Token, NodeID: options.ID, Proof: options.Secrets.Seal(joinProof, []byte(options.Token)),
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
