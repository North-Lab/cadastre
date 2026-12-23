package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/oidc"
)

const (
	identityProviderID = "identity-provider"
	identityTag        = "Logging in"
	sessionLifetime    = 8 * time.Hour
	verifyTimeout      = 15 * time.Second
)

type IdentityProviderSettings struct {
	Issuer         string   `json:"issuer" example:"https://id.example.com" doc:"The provider's issuer, exactly as its discovery document writes it. Another issuer ends every session."`
	ClientID       string   `json:"client_id" minLength:"1" doc:"The ID of Cadastre's client at the provider: a public one that may use the device-code flow. Another client ends every session."`
	AdminGroups    []string `json:"admin_groups" required:"false" nullable:"false" example:"[\"dns_admins\"]" doc:"The provider's groups whose members can do everything. This role wins for someone who has both."`
	ReadOnlyGroups []string `json:"read_only_groups" required:"false" nullable:"false" doc:"The provider's groups whose members can change nothing."`
}

type IdentityProvider struct {
	ID string `json:"id" enum:"identity-provider" doc:"Always the same, because there is only one."`
	IdentityProviderSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who set the identity provider or took it over. Nobody else can change or remove it."`
}

type Login struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
}

type NewSession struct {
	IDToken string `json:"id_token" doc:"The ID token that the identity provider gave at the end of the device-code flow."`
}

type Session struct {
	Subject   string    `json:"subject" doc:"The identity provider's stable ID for the person."`
	Role      string    `json:"role" enum:"admin,read-only"`
	ExpiresAt time.Time `json:"expires_at" doc:"The time from which the session no longer works."`
}

type CreatedSession struct {
	Session
	Value string `json:"value" doc:"The secret to send as a bearer token. No other request shows it, and Cadastre keeps only its hash."`
}

func registerIdentity(api huma.API, exempt *exceptions, options Options) {
	node := options.Node
	const (
		providerURL         = "/v1/identity-provider"
		providerTakeoverURL = providerURL + "/takeover"
		sessionURL          = "/v1/session"
	)
	operation := func(id, method, path, summary, description string, statuses ...int) huma.Operation {
		return described(newOperation(id, method, path, summary, identityTag, statuses...), description)
	}

	registerProtected(api, operation("get-identity-provider", http.MethodGet, providerURL, "The identity provider", "", http.StatusNotFound),
		func(context.Context, *struct{}) (*body[IdentityProvider], error) {
			provider, err := currentProvider(node)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[IdentityProvider]{fromProvider(provider)}, nil
		})

	creation := operation("create-identity-provider", http.MethodPost, providerURL, "Set the identity provider, unless there is one",
		"It is a conflict if there is one already, even with the same settings. The node does not ask the provider anything until someone logs in.", http.StatusConflict)
	creation.DefaultStatus = http.StatusCreated
	registerProtected(api, creation,
		func(ctx context.Context, in *body[IdentityProviderSettings]) (*body[IdentityProvider], error) {
			return changeProvider(ctx, node, identity.CreateProvider, in.Body)
		})

	registerProtected(api, operation("replace-identity-provider", http.MethodPut, providerURL, "Replace the identity provider's settings",
		"A change of the groups applies to every session at once. Another issuer or client ends every session.", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *body[IdentityProviderSettings]) (*body[IdentityProvider], error) {
			return changeProvider(ctx, node, identity.ReplaceProvider, in.Body)
		})

	registerProtected(api, operation("delete-identity-provider", http.MethodDelete, providerURL, "Remove the identity provider",
		"Ends every session. API tokens and the emergency admin still work.", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			_, err := node.ChangeIdentity(writerOf(ctx), identity.Change{Operation: identity.DeleteProvider})
			return nil, toHTTP(err)
		})

	registerProtected(api, operation("take-over-identity-provider", http.MethodPost, providerTakeoverURL, "Become the identity provider's owner",
		takeoverText, http.StatusNotFound),
		func(ctx context.Context, _ *struct{}) (*body[IdentityProvider], error) {
			return applyToProvider(ctx, node, identity.Change{Operation: identity.TakeOverProvider})
		})

	registerPublic(api, exempt, operation("get-login", http.MethodGet, "/v1/login", "What a client needs to log someone in",
		"", http.StatusNotFound, http.StatusServiceUnavailable),
		func(context.Context, *struct{}) (*body[Login], error) {
			provider, err := loginProvider(node)
			if err != nil {
				return nil, err
			}
			return &body[Login]{Login{provider.Issuer, provider.ClientID}}, nil
		})

	logins := &logins{node: node, log: options.Log, transport: options.Transport, guard: newLoginGuard()}
	login := operation("create-session", http.MethodPost, sessionURL, "Log in",
		"Checks the ID token with the identity provider. Someone in none of the mapped groups gets 403.",
		http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	login.DefaultStatus = http.StatusCreated
	registerPublic(api, exempt, login, logins.create)

	registerProtected(api, operation("get-session", http.MethodGet, sessionURL, "The session that the request uses",
		"The emergency admin and API tokens have none.", http.StatusNotFound),
		func(ctx context.Context, _ *struct{}) (*body[Session], error) {
			used, err := sessionOf(ctx)
			if err != nil {
				return nil, err
			}
			return &body[Session]{fromSession(*used.session, used.role)}, nil
		})

	registerForEveryRole(api, exempt, operation("delete-session", http.MethodDelete, sessionURL, "Log out",
		"Ends the session that the request uses. It stops working at once.", http.StatusNotFound),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			used, err := sessionOf(ctx)
			if err != nil {
				return nil, err
			}
			_, err = node.ChangeIdentity(writerOf(ctx), identity.Change{Operation: identity.DeleteSession, Session: used.session})
			return nil, toHTTP(err)
		})
}

func currentProvider(node *cluster.Node) (identity.Provider, error) {
	store, err := node.Identity()
	if err != nil {
		return identity.Provider{}, err
	}
	return store.Provider()
}

func loginProvider(node *cluster.Node) (identity.Provider, error) {
	provider, err := currentProvider(node)
	return provider, loginError(err)
}

// loginError answers people who are not logged in yet, so why the node is not
// ready stays in its log.
func loginError(err error) error {
	if errors.Is(err, cluster.ErrUnavailable) {
		return huma.Error503ServiceUnavailable("the node cannot log anyone in now")
	}
	return toHTTP(err)
}

func changeProvider(ctx context.Context, node *cluster.Node, operation identity.Operation, wanted IdentityProviderSettings) (*body[IdentityProvider], error) {
	return applyToProvider(ctx, node, identity.Change{Operation: operation, Provider: &identity.Provider{
		Issuer: wanted.Issuer, ClientID: wanted.ClientID, AdminGroups: wanted.AdminGroups, ReadOnlyGroups: wanted.ReadOnlyGroups,
	}})
}

func applyToProvider(ctx context.Context, node *cluster.Node, change identity.Change) (*body[IdentityProvider], error) {
	applied, err := node.ChangeIdentity(writerOf(ctx), change)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[IdentityProvider]{fromProvider(*applied.Provider)}, nil
}

func fromProvider(p identity.Provider) IdentityProvider {
	list := func(groups []string) []string { return append([]string{}, groups...) }
	return IdentityProvider{identityProviderID, IdentityProviderSettings{p.Issuer, p.ClientID, list(p.AdminGroups), list(p.ReadOnlyGroups)}, fromOwner(p.Owner)}
}

func fromSession(s identity.Session, role access.Role) Session {
	return Session{s.Subject, string(role), s.ExpiresAt}
}

func sessionOf(ctx context.Context) (caller, error) {
	used, _ := ctx.Value(callerKey{}).(caller)
	if used.session == nil {
		return caller{}, huma.Error404NotFound("the request does not use a session, but an API token or the emergency admin's password")
	}
	return used, nil
}

type logins struct {
	node *cluster.Node
	log  *slog.Logger
	// transport carries the requests to the identity provider.
	transport http.RoundTripper
	// guard also keeps strangers from using the node to flood the identity
	// provider. It counts forged ID tokens, and the emergency admin has another.
	guard *loginGuard
}

type loginRequest struct {
	Body NewSession
	from netip.Addr
}

func (r *loginRequest) Resolve(ctx huma.Context) []error {
	r.from = clientOf(ctx.RemoteAddr())
	return nil
}

func (l *logins) create(ctx context.Context, in *loginRequest) (*body[CreatedSession], error) {
	provider, err := loginProvider(l.node)
	if err != nil {
		return nil, err
	}
	person, err := l.verify(ctx, provider, in)
	if err != nil {
		return nil, err
	}
	role, ok := provider.RoleOf(person.Groups)
	if !ok {
		return nil, huma.Error403Forbidden(noRole(person.Groups))
	}
	value := identity.NewValue()
	now := time.Now().UTC().Truncate(time.Second)
	session := identity.Session{
		ID: newID(), Issuer: provider.Issuer, Subject: person.Subject, ClientID: provider.ClientID,
		Groups: person.Groups, ExpiresAt: now.Add(sessionLifetime), Hash: access.Hash(value),
	}
	_, err = l.node.ChangeIdentity(session.Identity(), identity.Change{Operation: identity.CreateSession, Session: &session, At: now})
	if err != nil {
		l.log.Warn("a session could not be stored", "error", err)
		return nil, loginError(err)
	}
	return &body[CreatedSession]{CreatedSession{fromSession(session, role), value}}, nil
}

// verify refuses what is plainly wrong before it waits for a turn.
func (l *logins) verify(ctx context.Context, provider identity.Provider, in *loginRequest) (oidc.Person, error) {
	invalid := func(err error) error { return huma.Error401Unauthorized("the ID token is not valid: " + err.Error()) }
	if err := oidc.CheckClaims(ctx, provider.Issuer, provider.ClientID, in.Body.IDToken); err != nil {
		return oidc.Person{}, invalid(err)
	}
	turn, err := l.guard.enter(ctx, in.from)
	if err != nil {
		return oidc.Person{}, err
	}
	defer turn.leave()
	// Someone who hangs up must not end the check, or their forged token would
	// not count.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), verifyTimeout)
	defer cancel()
	person, err := oidc.Verify(ctx, l.transport, provider.Issuer, provider.ClientID, in.Body.IDToken)
	if errors.Is(err, oidc.ErrUnavailable) {
		l.log.Warn("a login could not be checked", "issuer", provider.Issuer, "error", err)
		return oidc.Person{}, huma.Error503ServiceUnavailable("the node cannot check logins with the identity provider now; its log says why")
	}
	if err != nil {
		turn.failed()
		return oidc.Person{}, invalid(err)
	}
	turn.succeeded()
	return person, nil
}

func noRole(groups []string) string {
	if len(groups) == 0 {
		return "you may not use Cadastre: the identity provider says that you are in no groups. Ask an admin to add you to one that has a role in Cadastre"
	}
	quoted := make([]string, len(groups))
	for i, group := range groups {
		quoted[i] = fmt.Sprintf("%q", group)
	}
	return "you may not use Cadastre: none of your groups has a role in it. They are " + strings.Join(quoted, ", ")
}
