package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/nodes"
)

const nodesTag = "Nodes"

type Node struct {
	ID      string `json:"id" example:"dns-2" doc:"The node.id of its bootstrap file."`
	Address string `json:"address,omitempty" example:"192.0.2.2:8444" doc:"Where the other nodes reach it. Absent for a node that has not started since it joined, and for one without a cluster.address."`
	State   string `json:"state" enum:"joined,catching-up,active" doc:"A joined node has used its join token and has not started yet. One that is catching up does not answer yet. An active node counts for the quorum, whether it can be reached now or not."`
	Version string `json:"version,omitempty" example:"v0.1.0" doc:"The version of Cadastre with which it last started or joined."`
	Format  int    `json:"reads_format,omitempty" example:"1" doc:"The newest format that this version reads. A new format starts once every node reads it."`
}

type NodeList struct {
	Nodes []Node `json:"nodes" nullable:"false"`
}

type JoinTokenSettings struct {
	ValidMinutes int32 `json:"valid_minutes,omitempty" minimum:"1" maximum:"1440" default:"60" doc:"How long the token can be used, in minutes."`
}

type JoinToken struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at" doc:"The time from which the token no longer works."`
}

type CreatedJoinToken struct {
	JoinToken
	Value string `json:"value" doc:"The secret to give to cadastre join on the new node. No other request shows it, and Cadastre keeps only its hash."`
}

type JoinTokenList struct {
	Tokens []JoinToken `json:"join_tokens" nullable:"false"`
}

func registerNodes(api huma.API, node *cluster.Node) {
	const (
		nodesURL  = "/v1/nodes"
		nodeURL   = nodesURL + "/{node_id}"
		tokensURL = "/v1/join-tokens"
		tokenURL  = tokensURL + "/{join_token_id}"
	)

	registerProtected(api, newOperation("list-nodes", http.MethodGet, nodesURL, "Every node of the cluster", nodesTag),
		func(context.Context, *struct{}) (*body[NodeList], error) {
			return readFrom(node.Nodes, func(all []cluster.NodeInfo) (NodeList, error) {
				return NodeList{convert(all, func(n cluster.NodeInfo) Node {
					return Node{n.ID, n.Address, string(n.State), n.Reads.Version, n.Reads.Format}
				})}, nil
			})
		})

	registerProtected(api, described(newOperation("remove-node", http.MethodDelete, nodeURL, "Remove a node from the cluster", nodesTag, http.StatusNotFound, http.StatusConflict),
		"The node stops, and needs a new join token and an empty data directory to come back. It is a conflict if it is the only node, or if too few of the others can be reached to make changes without it, or if another node has joined with that ID since the request."),
		func(ctx context.Context, in *struct {
			NodeID string `path:"node_id"`
		}) (*struct{}, error) {
			return nil, toHTTP(node.RemoveNode(ctx, originOf(ctx), in.NodeID))
		})

	registerProtected(api, described(newOperation("list-join-tokens", http.MethodGet, tokensURL, "The join tokens that can still be used", nodesTag),
		"Leaves out those that were used or have expired."),
		func(context.Context, *struct{}) (*body[JoinTokenList], error) {
			return readFrom(node.JoinTokens, func(all []nodes.JoinToken) (JoinTokenList, error) {
				return JoinTokenList{convert(all, fromJoinToken)}, nil
			})
		})

	create := described(newOperation("create-join-token", http.MethodPost, tokensURL, "Create a join token", nodesTag, http.StatusConflict),
		"Lets one new node into the cluster, once. Only this answer has the token's value. Each request makes another token. It is a conflict if the node has no cluster.address in its bootstrap file.")
	create.DefaultStatus = http.StatusCreated
	registerProtected(api, create,
		func(ctx context.Context, in *body[JoinTokenSettings]) (*body[CreatedJoinToken], error) {
			token, value, err := node.CreateJoinToken(originOf(ctx), time.Duration(in.Body.ValidMinutes)*time.Minute)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[CreatedJoinToken]{CreatedJoinToken{fromJoinToken(token), value}}, nil
		})

	registerProtected(api, described(newOperation("delete-join-token", http.MethodDelete, tokenURL, "Delete a join token", nodesTag, http.StatusNotFound),
		"The token stops working at once. Any admin can delete it, because join tokens have no owner."),
		func(ctx context.Context, in *struct {
			JoinTokenID string `path:"join_token_id"`
		}) (*struct{}, error) {
			return nil, toHTTP(node.DeleteJoinToken(originOf(ctx), in.JoinTokenID))
		})
}

func fromJoinToken(t nodes.JoinToken) JoinToken { return JoinToken{t.ID, t.ExpiresAt} }
