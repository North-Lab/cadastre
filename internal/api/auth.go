package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/password"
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
	exempt             *exceptions
	// logins also keeps strangers' guesses from taking every CPU away from DNS,
	// because checking a password is slow on purpose.
	logins   *loginGuard
	recorder *loginRecorder
}

func newAuthenticator(options Options, exempt *exceptions) *authenticator {
	return &authenticator{
		node: options.Node, emergencyAdminHash: options.EmergencyAdminHash, exempt: exempt,
		logins:   newLoginGuard(),
		recorder: newLoginRecorder(options.Node.RecordLogin, options.Log),
	}
}

// require wraps the whole router, so an unknown path also answers 401 and a
// new operation cannot be left open by mistake.
func (a *authenticator) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.exempt.public.include(r) {
			next.ServeHTTP(w, r)
			return
		}
		caller, refusal := a.authenticate(r)
		if refusal == nil && !a.exempt.everyRole.include(r) {
			refusal = caller.checkRole(r.Method)
		}
		if refusal != nil {
			refuse(w, refusal)
			return
		}
		caller.client = clientOf(r.RemoteAddr)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, caller)))
	})
}

func refuse(w http.ResponseWriter, err error) {
	if with, ok := errors.AsType[huma.HeadersError](err); ok {
		maps.Copy(w.Header(), with.GetHeaders())
	}
	refusal, ok := errors.AsType[huma.StatusError](err)
	if !ok {
		refusal = huma.Error500InternalServerError("the credentials could not be checked")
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
	role access.Role
	// credential is what they used, for a refusal to name.
	credential string
	// writer owns what they create.
	writer owners.Owner
	client netip.Addr
	// session is nil unless they used one.
	session *identity.Session
}

func (c caller) checkRole(method string) huma.StatusError {
	switch {
	case c.role == "":
		return huma.Error403Forbidden("none of your groups has a role in Cadastre any more")
	case c.role != access.Admin && !changesNothing(method):
		return huma.Error403Forbidden("a read-only " + c.credential + " cannot change anything")
	default:
		return nil
	}
}

type callerKey struct{}

// originOf returns where the request comes from that a handler of a protected
// operation is answering.
func originOf(ctx context.Context) audit.Origin {
	from, _ := ctx.Value(callerKey{}).(caller)
	return newOrigin(from.writer, from.client)
}

func newOrigin(writer owners.Owner, client netip.Addr) audit.Origin {
	return audit.Origin{Writer: writer, Route: audit.API, Client: client.String()}
}

func (a *authenticator) authenticate(r *http.Request) (caller, error) {
	value, ok := bearerToken(r)
	switch {
	case !ok:
		admin := owners.Owner{Kind: owners.EmergencyAdmin, Name: emergencyAdminUser}
		if err := a.checkEmergencyAdmin(r); err != nil {
			return caller{}, err
		}
		client := clientOf(r.RemoteAddr)
		a.recorder.loggedIn(client, newOrigin(admin, client))
		return caller{role: access.Admin, credential: "password", writer: admin}, nil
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
	return caller{role: token.Role, credential: "token", writer: token.Identity()}, nil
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
	return caller{role: role, credential: "session", writer: session.Identity(), session: &session}, nil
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

func (a *authenticator) checkEmergencyAdmin(r *http.Request) error {
	user, given, ok := r.BasicAuth()
	if !ok || user != emergencyAdminUser {
		return errUnauthorized
	}
	client := clientOf(r.RemoteAddr)
	turn, err := a.logins.enter(r.Context(), client)
	if err != nil {
		return err
	}
	defer turn.leave()
	if !password.Matches(a.emergencyAdminHash, []byte(given)) {
		turn.failed()
		return errUnauthorized
	}
	turn.succeeded()
	return nil
}
