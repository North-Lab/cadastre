package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/problem"
)

// Nodes send each other these requests as JSON over HTTP, on connections of the
// link. All but the last are only for nodes of the cluster. The forms of attendance and of
// joinRequest can never change: a node of any version sends them, to hear whether it can
// take part.
const (
	changePath = "/change"
	attendPath = "/attend"
	removePath = "/remove"
	// committedPath only asks how far the log is committed.
	committedPath = "/committed"
	pingPath      = "/ping"
	joinPath      = "/join"
)

const (
	// maxRequest is far more than the largest change that the API accepts.
	maxRequest     = 32 << 20
	maxJoinRequest = 4 << 10
	requestTimeout = 30 * time.Second
	pingTimeout    = 2 * time.Second
)

var (
	// ErrRemoved means that the others no longer accept this node.
	ErrRemoved = errors.New("this node was removed from the cluster")

	errNotLeader = errors.New("the node does not lead the cluster")
	errNoLeader  = fmt.Errorf("%w: this node reaches no leader, so it has no quorum and takes no changes", ErrUnavailable)
	// errNotSent means that the other node never got the request.
	errNotSent = errors.New("the other node cannot be reached")
	// errNoAnswer means that it may have got the request.
	errNoAnswer = errors.New("the other node gave no answer, so what was asked for may have been done or not")
)

// failure is the body of every answer that is not 200.
type failure struct {
	// Leader is the address of the leader if the node that answers is not it.
	Leader string `json:"leader,omitempty"`
	// Reason leaves out the text of ErrUnavailable, which the node that asked adds.
	Reason  string   `json:"reason"`
	Refusal *refusal `json:"refusal,omitempty"`
}

// refusal is a *problem.Problem as nodes send it, also to one of another version.
type refusal struct {
	Kind   string       `json:"kind"`
	Type   problem.Type `json:"type,omitempty"`
	Field  string       `json:"field,omitempty"`
	Reason string       `json:"reason"`
}

// refusalKinds are part of what nodes send, so a name never changes.
var refusalKinds = map[problem.Kind]string{
	problem.Invalid:  "invalid",
	problem.Conflict: "conflict",
	problem.NotFound: "not-found",
}

func newRefusal(p *problem.Problem) *refusal {
	return &refusal{refusalKinds[p.Kind], p.Type, p.Field, p.Reason}
}

// problem returns nil for a kind that only a newer version knows.
func (r *refusal) problem() *problem.Problem {
	if r == nil {
		return nil
	}
	for kind, name := range refusalKinds {
		if name == r.Kind {
			return &problem.Problem{Kind: kind, Type: r.Type, Field: r.Field, Reason: r.Reason}
		}
	}
	return nil
}

type attendance struct {
	// Address is where the others reach the node.
	Address string `json:"address"`
	// CaughtUp asks for a vote, which only a node that has every change may get.
	CaughtUp bool `json:"caught_up"`
	// Reads is what the node can read.
	Reads nodes.Reads `json:"reads"`
}

// pong is the answer to a ping.
type pong struct {
	// CaughtUp is whether the node has every change from before its start, and has said
	// which version it is.
	CaughtUp bool `json:"caught_up"`
}

type attended struct {
	// Index is how far the log was committed.
	Index  uint64 `json:"index"`
	Voting bool   `json:"voting"`
}

type removal struct {
	Origin audit.Origin `json:"origin"`
	NodeID string       `json:"node_id"`
	// Number is that of the node when somebody asked, or 0 if the roster had none with the
	// ID. One with another number has joined since.
	Number uint64 `json:"number"`
}

type committed struct {
	Index uint64 `json:"index"`
}

type nodeKey struct{}

func (n *Node) serveRequests() *http.Server {
	server := n.requestServer()
	go server.Serve(n.link.Requests())
	return server
}

func (n *Node) requestServer() *http.Server {
	cluster, strangers := http.NewServeMux(), http.NewServeMux()
	handle(cluster, changePath, maxRequest, func(r *http.Request, change proposal) (committed, error) {
		return n.changeForAnother(change)
	})
	handle(cluster, attendPath, maxJoinRequest, func(r *http.Request, from attendance) (attended, error) {
		return n.attend(r.Context().Value(nodeKey{}).(link.Identity), from)
	})
	handle(cluster, removePath, maxJoinRequest, func(r *http.Request, asked removal) (committed, error) {
		index, err := n.removeAsLeader(r.Context(), asked)
		return committed{index}, err
	})
	handle(cluster, committedPath, maxJoinRequest, func(*http.Request, struct{}) (committed, error) { return n.committedAsLeader() })
	// A node without room does not count for the quorum, although it answers.
	handle(cluster, pingPath, maxJoinRequest, func(*http.Request, struct{}) (pong, error) {
		return pong{n.caughtUp.Load() && n.state.unreadable() == nil}, n.store.checkRoom()
	})
	handle(strangers, joinPath, maxJoinRequest, n.admit)

	return &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			node, ok := r.Context().Value(nodeKey{}).(link.Identity)
			switch {
			case !ok:
				strangers.ServeHTTP(w, r)
			case !n.link.Has(node):
				answer(w, http.StatusGone, failure{Reason: ErrRemoved.Error()})
			default:
				cluster.ServeHTTP(w, r)
			}
		}),
		ConnContext: func(ctx context.Context, from net.Conn) context.Context {
			if connection, ok := from.(*link.Conn); ok && connection.Node != nil {
				return context.WithValue(ctx, nodeKey{}, *connection.Node)
			}
			return ctx
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       requestTimeout,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(n.log.Handler(), slog.LevelInfo),
	}
}

func handle[In, Out any](mux *http.ServeMux, path string, limit int64, do func(*http.Request, In) (Out, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := decode(http.MaxBytesReader(w, r.Body, limit), &in); err != nil {
			answer(w, http.StatusBadRequest, failure{Reason: "this version of Cadastre cannot read the request: " + err.Error()})
			return
		}
		out, err := do(r, in)
		if err == nil {
			answer(w, http.StatusOK, out)
			return
		}
		failed := failure{Reason: strings.TrimPrefix(err.Error(), ErrUnavailable.Error()+": ")}
		var elsewhere *leaderElsewhere
		var refused *problem.Problem
		switch {
		case errors.As(err, &elsewhere):
			failed.Leader = elsewhere.address
			answer(w, http.StatusMisdirectedRequest, failed)
		case errors.Is(err, ErrRemoved):
			answer(w, http.StatusGone, failed)
		case errors.As(err, &refused):
			failed.Refusal = newRefusal(refused)
			answer(w, http.StatusConflict, failed)
		default:
			answer(w, http.StatusServiceUnavailable, failed)
		}
	})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// leaderElsewhere sends whoever asked on to the leader. Nothing was done.
type leaderElsewhere struct{ address string }

func (e *leaderElsewhere) Error() string { return errNotLeader.Error() }

func (e *leaderElsewhere) Unwrap() error { return errNotLeader }

func (n *Node) elsewhere() error {
	leader, _ := n.raft.LeaderWithID()
	return &leaderElsewhere{string(leader)}
}

func isNotLeader(err error) bool {
	return errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipTransferInProgress)
}

func newRequester(dial func(ctx context.Context, address string) (net.Conn, error)) *http.Client {
	return &http.Client{Timeout: requestTimeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			connection, err := dial(ctx, address)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errNotSent, err)
			}
			return connection, nil
		},
		// On a connection from before, a request to a node that has just died looks like
		// one that it had begun with, and so could not go to another node.
		DisableKeepAlives: true,
	}}
}

func post[Out any](ctx context.Context, requester *http.Client, address, path string, in any) (Out, error) {
	var out Out
	encoded, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	// The link encrypts, so for HTTP the connection is a plain one.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+path, bytes.NewReader(encoded))
	if err != nil {
		return out, err
	}
	response, err := requester.Do(request)
	if errors.Is(err, errNotSent) {
		return out, err
	}
	if err != nil {
		return out, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	defer response.Body.Close()
	body := io.LimitReader(response.Body, maxRequest)
	if response.StatusCode == http.StatusOK {
		if err := json.NewDecoder(body).Decode(&out); err != nil {
			return out, fmt.Errorf("%w: %w", errNoAnswer, err)
		}
		return out, nil
	}
	var failed failure
	if err := json.NewDecoder(body).Decode(&failed); err != nil {
		return out, fmt.Errorf("the node at %s answered %s", address, response.Status)
	}
	refused := failed.Refusal.problem()
	switch {
	case response.StatusCode == http.StatusGone:
		return out, ErrRemoved
	case response.StatusCode == http.StatusMisdirectedRequest:
		return out, &leaderElsewhere{failed.Leader}
	case refused != nil:
		return out, refused
	default:
		return out, fmt.Errorf("%w: %s", ErrUnavailable, failed.Reason)
	}
}

// askLeader sends a request to the leader, wherever it is. It asks another node
// only while no node has begun with the request.
func askLeader[Out any](ctx context.Context, n *Node, path string, in any) (Out, error) {
	var none Out
	asked := map[string]bool{}
	waiting := n.addresses()
	for len(waiting) > 0 {
		address := waiting[0]
		waiting = waiting[1:]
		if asked[address] {
			continue
		}
		asked[address] = true
		out, err := post[Out](ctx, n.requester, address, path, in)
		var elsewhere *leaderElsewhere
		switch {
		case err == nil:
			return out, nil
		case errors.As(err, &elsewhere):
			if elsewhere.address != "" && elsewhere.address != n.link.Address() {
				waiting = append([]string{elsewhere.address}, waiting...)
			}
		case errors.Is(err, ErrRemoved):
			n.markRemoved()
			return none, err
		case !errors.Is(err, errNotSent):
			return none, unavailable(err)
		}
	}
	return none, errNoLeader
}

// unavailable keeps a refusal, or no error, as it is.
func unavailable(err error) error {
	if err == nil {
		return nil
	}
	var refusal *problem.Problem
	if errors.As(err, &refusal) || errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}
