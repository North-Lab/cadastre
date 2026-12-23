package api

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/password"
	"github.com/North-Lab/cadastre/internal/tokens"
)

const (
	emergencyAdminUser   = "admin"
	emergencyAdminScheme = "emergencyAdmin"
	apiTokenScheme       = "apiToken"
	// Checking a password is slow on purpose. This keeps strangers' guesses
	// from taking every CPU away from DNS. It must stay 1, which also protects logins.
	concurrentPasswordChecks = 1
)

// publicOperations need no credentials. Each is a method and a path.
type publicOperations map[string]bool

func (p publicOperations) add(operation huma.Operation) {
	p[operation.Method+" "+operation.Path] = true
}

// allow treats HEAD as GET, as the router does.
func (p publicOperations) allow(r *http.Request) bool {
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	return p[method+" "+r.URL.Path]
}

// changesNothing decides what a read-only token may do, so a GET operation must
// never change anything.
func changesNothing(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

var errUnauthorized = huma.Error401Unauthorized("valid credentials are required")

type authenticator struct {
	node               *cluster.Node
	emergencyAdminHash string
	public             publicOperations
	checks             chan struct{}
	// logins belongs to whoever holds the one place in checks.
	logins throttle
}

func newAuthenticator(options Options, public publicOperations) *authenticator {
	return &authenticator{options.Node, options.EmergencyAdminHash, public, make(chan struct{}, concurrentPasswordChecks), throttle{}}
}

// require wraps the whole router, so an unknown path also answers 401 and a
// new operation cannot be left open by mistake.
func (a *authenticator) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.public.allow(r) {
			next.ServeHTTP(w, r)
			return
		}
		role, refusal := a.authenticate(r)
		if refusal == nil && role != tokens.Admin && !changesNothing(r.Method) {
			refusal = huma.Error403Forbidden("a read-only token cannot change anything")
		}
		if refusal != nil {
			refuse(w, refusal)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func refuse(w http.ResponseWriter, refusal huma.StatusError) {
	if delayed, ok := refusal.(tooManyFailures); ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(delayed.wait.Seconds()))))
		refusal = delayed.StatusError
	}
	if refusal.GetStatus() == http.StatusUnauthorized {
		w.Header().Add("WWW-Authenticate", `Basic realm="cadastre"`)
		w.Header().Add("WWW-Authenticate", `Bearer realm="cadastre"`)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(refusal.GetStatus())
	json.NewEncoder(w).Encode(refusal)
}

func (a *authenticator) authenticate(r *http.Request) (tokens.Role, huma.StatusError) {
	if value, ok := bearerToken(r); ok {
		store, err := a.node.Tokens()
		if err != nil {
			// Nobody is logged in yet, so the reason stays in the node's log.
			return "", huma.Error503ServiceUnavailable("the node cannot check API tokens now")
		}
		token, ok := store.Authenticate(value, time.Now())
		if !ok {
			return "", errUnauthorized
		}
		return token.Role, nil
	}
	if refusal := a.checkEmergencyAdmin(r); refusal != nil {
		return "", refusal
	}
	return tokens.Admin, nil
}

func bearerToken(r *http.Request) (string, bool) {
	scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.TrimSpace(value), strings.EqualFold(scheme, "Bearer")
}

// checkEmergencyAdmin takes its turn before it looks at the client's failures,
// so that logins sent at the same time do not avoid the delay.
func (a *authenticator) checkEmergencyAdmin(r *http.Request) huma.StatusError {
	user, given, ok := r.BasicAuth()
	if !ok || user != emergencyAdminUser {
		return errUnauthorized
	}
	select {
	case a.checks <- struct{}{}:
		defer func() { <-a.checks }()
	case <-r.Context().Done():
		return errUnauthorized
	}
	client := clientOf(r)
	if wait := a.logins.wait(client); wait > 0 {
		return tooManyFailures{huma.Error429TooManyRequests("too many failed logins from this address; Retry-After says how many seconds to wait"), wait}
	}
	if !password.Matches(a.emergencyAdminHash, []byte(given)) {
		a.logins.failed(client)
		return errUnauthorized
	}
	a.logins.succeeded(client)
	return nil
}

type tooManyFailures struct {
	huma.StatusError
	wait time.Duration
}
