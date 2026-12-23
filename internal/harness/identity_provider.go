package harness

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const ClientID = "cadastre-cli"

// IdentityProvider is a fake OpenID Connect provider with the device-code flow.
type IdentityProvider struct {
	URL string
	// A test can set these before a login, in place of the usual answers.
	VerificationURI string
	UserCode        string
	TokenEndpoint   string
	// ExpiresIn is how many seconds a login waits for approval.
	ExpiresIn int
	// Scopes are those that the provider says it supports. It says nothing about
	// them by default. If groups is not among them, it refuses that scope and
	// gives everyone's groups without it.
	Scopes []string

	t       testing.TB
	server  *httptest.Server
	keys    [2]*ecdsa.PrivateKey
	arrived chan struct{}
	stop    chan struct{}

	mu       sync.Mutex
	stalled  chan struct{}
	stumbles int
	keysFail bool
	keysURL  string
	pending  map[string]pendingLogin // by user code
	outcomes map[string]map[string]string
}

type pendingLogin struct {
	deviceCode string
	getsGroups bool
}

func NewIdentityProvider(t testing.TB) *IdentityProvider {
	t.Helper()
	p := &IdentityProvider{
		t: t, arrived: make(chan struct{}, 100), stop: make(chan struct{}),
		pending: map[string]pendingLogin{}, outcomes: map[string]map[string]string{},
	}
	for i := range p.keys {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		p.keys[i] = key
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		keysURL := cmp.Or(p.keysURL, p.URL+"/keys")
		p.mu.Unlock()
		document := map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/authorize",
			"token_endpoint":                        cmp.Or(p.TokenEndpoint, p.URL+"/token"),
			"device_authorization_endpoint":         p.URL + "/device",
			"jwks_uri":                              keysURL,
			"id_token_signing_alg_values_supported": []string{"ES256"},
		}
		if p.Scopes != nil {
			document["scopes_supported"] = p.Scopes
		}
		answer(w, http.StatusOK, document)
	})
	mux.HandleFunc("GET /keys", p.showKeys)
	mux.HandleFunc("POST /device", p.startDevice)
	mux.HandleFunc("POST /token", p.pollDevice)
	p.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		stalled := p.stalled
		p.mu.Unlock()
		p.arrived <- struct{}{}
		if stalled != nil {
			select {
			case <-stalled:
			case <-p.stop:
				return
			}
		}
		mux.ServeHTTP(w, r)
	}))
	p.URL = p.server.URL
	t.Cleanup(func() {
		close(p.stop)
		p.server.Close()
	})
	return p
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (p *IdentityProvider) showKeys(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	fail := p.keysFail
	p.mu.Unlock()
	if fail {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	answer(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: p.keys[0].Public(), KeyID: "key", Algorithm: "ES256", Use: "sig"}}})
}

// FailKeys makes the address of the keys answer with an error.
func (p *IdentityProvider) FailKeys() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keysFail = true
}

// ServeKeysWithoutTLS names a plain http address that gives the right keys.
func (p *IdentityProvider) ServeKeysWithoutTLS() {
	p.t.Helper()
	plain := httptest.NewServer(http.HandlerFunc(p.showKeys))
	p.t.Cleanup(plain.Close)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keysFail, p.keysURL = false, plain.URL
}

func (p *IdentityProvider) startDevice(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("client_id") != ClientID {
		answer(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	const groups = "groups"
	asked := slices.Contains(strings.Fields(r.FormValue("scope")), groups)
	hasScope := p.Scopes == nil || slices.Contains(p.Scopes, groups)
	if asked && !hasScope {
		answer(w, http.StatusBadRequest, map[string]string{"error": "invalid_scope"})
		return
	}
	deviceCode, userCode := rand.Text(), cmp.Or(p.UserCode, rand.Text()[:8])
	p.mu.Lock()
	p.pending[userCode] = pendingLogin{deviceCode, asked || !hasScope}
	p.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{
		"device_code": deviceCode, "user_code": userCode, "verification_uri": cmp.Or(p.VerificationURI, p.URL+"/activate"),
		"expires_in": cmp.Or(p.ExpiresIn, 60), "interval": 1,
	})
}

func (p *IdentityProvider) pollDevice(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.stumbles > 0 {
		p.stumbles--
		stumble := p.stumbles
		p.mu.Unlock()
		if stumble%2 == 0 {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	outcome := p.outcomes[r.FormValue("device_code")]
	p.mu.Unlock()
	switch {
	case outcome == nil:
		answer(w, http.StatusBadRequest, map[string]string{"error": "authorization_pending"})
	case outcome["error"] != "":
		answer(w, http.StatusBadRequest, outcome)
	default:
		answer(w, http.StatusOK, outcome)
	}
}

// Approve finishes the login that shows userCode, as a person with these claims.
// The ID token has their groups only if the login asked for them.
func (p *IdentityProvider) Approve(userCode string, claims map[string]any) {
	p.t.Helper()
	p.mu.Lock()
	getsGroups := p.pending[userCode].getsGroups
	p.mu.Unlock()
	if !getsGroups {
		claims = maps.Clone(claims)
		delete(claims, "groups")
	}
	p.finish(userCode, map[string]string{"access_token": "unused", "token_type": "Bearer", "id_token": p.Token(claims)})
}

func (p *IdentityProvider) Deny(userCode string) {
	p.t.Helper()
	p.finish(userCode, map[string]string{"error": "access_denied"})
}

// Expire answers that the login that shows userCode waited too long.
func (p *IdentityProvider) Expire(userCode string) {
	p.t.Helper()
	p.finish(userCode, map[string]string{"error": "expired_token"})
}

func (p *IdentityProvider) finish(userCode string, outcome map[string]string) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	login, ok := p.pending[userCode]
	if !ok {
		p.t.Fatalf("no login shows the code %q", userCode)
	}
	p.outcomes[login.deviceCode] = outcome
}

// Stumble makes the next two polls of a login fail: one with an error of a
// proxy, and one with a lost connection.
func (p *IdentityProvider) Stumble() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stumbles = 2
}

// Token is a signed ID token. The given claims replace the usual ones, and a
// nil removes one.
func (p *IdentityProvider) Token(claims map[string]any) string {
	p.t.Helper()
	return p.sign(p.keys[0], claims)
}

// ForgedToken names the provider's key, but another one signed it.
func (p *IdentityProvider) ForgedToken(claims map[string]any) string {
	p.t.Helper()
	return p.sign(p.keys[1], claims)
}

func (p *IdentityProvider) sign(key *ecdsa.PrivateKey, claims map[string]any) string {
	p.t.Helper()
	all := map[string]any{
		"iss": p.URL, "aud": ClientID, "sub": "subject-1",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	maps.Copy(all, claims)
	maps.DeleteFunc(all, func(_ string, value any) bool { return value == nil })
	payload, err := json.Marshal(all)
	if err != nil {
		p.t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "key"}}, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	signed, err := signer.Sign(payload)
	if err != nil {
		p.t.Fatal(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		p.t.Fatal(err)
	}
	return token
}

// Trust returns the environment in which a process trusts the provider.
func (p *IdentityProvider) Trust() []string {
	p.t.Helper()
	file := filepath.Join(p.t.TempDir(), "identity-provider.crt")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.server.Certificate().Raw})
	if err := os.WriteFile(file, certificate, 0o600); err != nil {
		p.t.Fatal(err)
	}
	return []string{"SSL_CERT_FILE=" + file}
}

// Stall leaves requests without an answer until the returned function is called.
func (p *IdentityProvider) Stall() (resume func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stalled := make(chan struct{})
	p.stalled = stalled
	for len(p.arrived) > 0 {
		<-p.arrived
	}
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.stalled = nil
		close(stalled)
	}
}

// AwaitRequest returns once a request has arrived since Stall.
func (p *IdentityProvider) AwaitRequest() {
	p.t.Helper()
	select {
	case <-p.arrived:
	case <-time.After(deadline):
		p.t.Fatal("nothing asked the identity provider")
	}
}

// Close makes the provider unreachable.
func (p *IdentityProvider) Close() { p.server.Close() }
