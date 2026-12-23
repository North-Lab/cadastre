package api

import (
	"encoding/json"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/password"
)

const (
	emergencyAdminUser   = "admin"
	emergencyAdminScheme = "emergencyAdmin"
	// Checking a password is slow on purpose. This keeps strangers' guesses
	// from taking every CPU away from DNS.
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

type authenticator struct {
	emergencyAdminHash string
	public             publicOperations
	checks             chan struct{}
}

func newAuthenticator(emergencyAdminHash string, public publicOperations) *authenticator {
	return &authenticator{emergencyAdminHash, public, make(chan struct{}, concurrentPasswordChecks)}
}

// require wraps the whole router, so an unknown path also answers 401 and a
// new operation cannot be left open by mistake.
func (a *authenticator) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.public.allow(r) || a.isEmergencyAdmin(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="cadastre"`)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(huma.Error401Unauthorized("valid credentials are required"))
	})
}

func (a *authenticator) isEmergencyAdmin(r *http.Request) bool {
	user, given, ok := r.BasicAuth()
	if !ok || user != emergencyAdminUser {
		return false
	}
	select {
	case a.checks <- struct{}{}:
		defer func() { <-a.checks }()
	case <-r.Context().Done():
		return false
	}
	return password.Matches(a.emergencyAdminHash, []byte(given))
}
