package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/bounded"
	"github.com/North-Lab/cadastre/internal/problem"
)

// askFor sends a request to a node that answers it with the error.
func askFor(t *testing.T, fails error) error {
	t.Helper()
	mux := http.NewServeMux()
	handle(mux, pingPath, maxJoinRequest, func(*http.Request, struct{}) (struct{}, error) { return struct{}{}, fails })
	return askServer(t, mux)
}

func askServer(t *testing.T, node http.Handler) error {
	t.Helper()
	server := httptest.NewServer(node)
	defer server.Close()
	_, err := post[struct{}](t.Context(), server.Client(), server.Listener.Addr().String(), pingPath, struct{}{})
	return err
}

func TestRefusalReachesTheNodeThatAsked(t *testing.T) {
	t.Parallel()
	for kind := range refusalKinds {
		want := &problem.Problem{Kind: kind, Type: problem.NotOwner, Field: "values[0]", Reason: "it is wrong"}
		var got *problem.Problem
		if err := askFor(t, fmt.Errorf("a change: %w", want)); !errors.As(err, &got) || !reflect.DeepEqual(got, want) {
			t.Errorf("%+v arrives as %#v", want, err)
		}
	}
}

// Nodes of two versions talk to each other, so these texts must stay as they are.
func TestRefusalIsSentTheSameWayByEveryVersion(t *testing.T) {
	t.Parallel()
	for kind, want := range map[problem.Kind]string{
		problem.Invalid:  `{"kind":"invalid","field":"ttl","reason":"no"}`,
		problem.Conflict: `{"kind":"conflict","field":"ttl","reason":"no"}`,
		problem.NotFound: `{"kind":"not-found","field":"ttl","reason":"no"}`,
	} {
		if got, err := json.Marshal(newRefusal(problem.New(kind, "ttl", "no"))); err != nil || string(got) != want {
			t.Errorf("a node sends %s, %v, want %s", got, err, want)
		}
	}
}

func TestRefusalOfAnUnknownKindKeepsItsReason(t *testing.T) {
	t.Parallel()
	err := askServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"reason":"too new","refusal":{"kind":"future","reason":"too new"}}`)
	}))
	var refusal *problem.Problem
	if errors.As(err, &refusal) || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "too new") {
		t.Errorf("it arrives as %#v", err)
	}
}

func TestUnavailableIsSaidOnce(t *testing.T) {
	t.Parallel()
	for _, fails := range []error{errors.New("the disk is full"), unavailable(errors.New("the disk is full"))} {
		want := ErrUnavailable.Error() + ": the disk is full"
		if err := askFor(t, fails); !errors.Is(err, ErrUnavailable) || err.Error() != want {
			t.Errorf("%q arrives as %q, want %q", fails, err, want)
		}
	}
}

// The other node closes the connections of one address above a limit.
func TestManyRequestsAtOnceShareFewConnections(t *testing.T) {
	t.Parallel()
	const requests = 200
	mux := http.NewServeMux()
	handle(mux, pingPath, maxJoinRequest, func(*http.Request, struct{}) (struct{}, error) { return struct{}{}, nil })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux}
	defer server.Close()
	go server.Serve(bounded.NewListener(listener, slog.New(slog.DiscardHandler)))
	requester := newRequester(func(ctx context.Context, address string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
	failed := make(chan error, requests)
	for range requests {
		go func() {
			_, err := post[struct{}](t.Context(), requester, listener.Addr().String(), pingPath, struct{}{})
			failed <- err
		}()
	}
	for range requests {
		if err := <-failed; err != nil {
			t.Fatal(err)
		}
	}
}
