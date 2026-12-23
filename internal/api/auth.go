package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/password"
	"github.com/North-Lab/cadastre/internal/tokens"
)

const (
	emergencyAdminUser   = "admin"
	emergencyAdminScheme = "emergencyAdmin"
	apiTokenScheme       = "apiToken"
	sessionScheme        = "session"
)

// exceptions are the operations open to more callers than the rule that only an
// admin makes changes allows.
type exceptions struct {
	// public operations need no credentials.
	public operations
	// everyRole operations are changes that a read-only caller may make too.
	everyRole operations
}

// operations holds the method and path of each.
type operations map[string]bool

func (o operations) add(operation huma.Operation) {
	o[operation.Method+" "+operation.Path] = true
}

// include treats HEAD as GET, as the router does.
func (o operations) include(r *http.Request) bool {
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	return o[method+" "+r.URL.Path]
}

// changesNothing decides what a read-only caller may do, so a GET operation must
// never change anything.
func changesNothing(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

var errUnauthorized = huma.Error401Unauthorized("valid credentials are required")

type authenticator struct {
	node               *cluster.Node
	emergencyAdminHash string
	access             *exceptions
	// loginTurn is a lock that a request can stop waiting for. It guards logins,
	// and because checking a password is slow on purpose, it also keeps
	// strangers' guesses from taking every CPU away from DNS.
	loginTurn chan struct{}
	logins    throttle
}

func newAuthenticator(options Options, access *exceptions) *authenticator {
	return &authenticator{
		node: options.Node, emergencyAdminHash: options.EmergencyAdminHash, access: access,
		loginTurn: make(chan struct{}, 1), logins: throttle{},
	}
}

// require wraps the whole router, so an unknown path also answers 401 and a
// new operation cannot be left open by mistake.
func (a *authenticator) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.access.public.include(r) {
			next.ServeHTTP(w, r)
			return
		}
		caller, refusal := a.authenticate(r)
		if refusal == nil && !a.access.everyRole.include(r) {
			refusal = caller.checkRole(r.Method)
		}
		if refusal != nil {
			refuse(w, refusal)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, caller)))
	})
}

func refuse(w http.ResponseWriter, refusal huma.StatusError) {
	if delayed, ok := refusal.(tooManyFailures); ok {
		w.Header().Set("Retry-After", retryAfter(delayed.wait))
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

// caller is whoever sent a request.
type caller struct {
	// role is empty for a session whose groups no longer have one.
	role tokens.Role
	// credential is what they used, for a refusal to name.
	credential string
	// session is nil unless they used one.
	session *identity.Session
}

func (c caller) checkRole(method string) huma.StatusError {
	switch {
	case c.role == "":
		return huma.Error403Forbidden("none of your groups has a role in Cadastre any more")
	case c.role != tokens.Admin && !changesNothing(method):
		return huma.Error403Forbidden("a read-only " + c.credential + " cannot change anything")
	default:
		return nil
	}
}

type callerKey struct{}

func (a *authenticator) authenticate(r *http.Request) (caller, huma.StatusError) {
	value, ok := bearerToken(r)
	switch {
	case !ok:
		return caller{role: tokens.Admin, credential: "password"}, a.checkEmergencyAdmin(r)
	case identity.IsValue(value):
		return a.checkSession(value)
	default:
		return a.checkToken(value)
	}
}

func (a *authenticator) checkToken(value string) (caller, huma.StatusError) {
	store, err := a.node.Tokens()
	if err != nil {
		return caller{}, errCannotCheck("API tokens")
	}
	token, ok := store.Authenticate(value, time.Now())
	if !ok {
		return caller{}, errUnauthorized
	}
	return caller{role: token.Role, credential: "token"}, nil
}

func (a *authenticator) checkSession(value string) (caller, huma.StatusError) {
	store, err := a.node.Identity()
	if err != nil {
		return caller{}, errCannotCheck("sessions")
	}
	session, role, ok := store.Authenticate(value, time.Now())
	if !ok {
		return caller{}, errUnauthorized
	}
	return caller{role, "session", &session}, nil
}

// errCannotCheck gives no reason, because nobody is logged in yet. It stays in
// the node's log.
func errCannotCheck(what string) huma.StatusError {
	return huma.Error503ServiceUnavailable("the node cannot check " + what + " now")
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
	case a.loginTurn <- struct{}{}:
		defer func() { <-a.loginTurn }()
	case <-r.Context().Done():
		return errUnauthorized
	}
	client := clientOf(r.RemoteAddr)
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
