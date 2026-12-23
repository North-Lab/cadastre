// Package oidc talks to the identity provider: a node checks ID tokens with it,
// and the command line logs people in with its device-code flow (ADR 0014).
package oidc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	requestTimeout = 10 * time.Second
	defaultExpiry  = 10 * time.Minute
)

// ErrUnavailable means that the identity provider gave no usable answer, which
// says nothing about the ID token.
var ErrUnavailable = errors.New("the identity provider cannot be used now")

type Person struct {
	// Subject is the provider's stable ID for the person.
	Subject string
	Groups  []string
}

// CheckClaims finds what is wrong with an ID token without asking the provider.
// It does not check the signature, so passing it proves nothing.
func CheckClaims(ctx context.Context, issuer, clientID, idToken string) error {
	verifier := oidc.NewVerifier(issuer, nil, &oidc.Config{
		ClientID: clientID, InsecureSkipSignatureCheck: true,
		SupportedSigningAlgs: []string{oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384, oidc.PS512, oidc.EdDSA},
	})
	token, err := verifier.Verify(ctx, idToken)
	if err != nil {
		return err
	}
	_, err = personIn(token, clientID)
	return err
}

// Verify checks an ID token that came from the device-code flow. It asks for
// the provider's keys every time: logins are rare, and a new key then works at
// once. The transport says how to reach the provider.
func Verify(ctx context.Context, transport http.RoundTripper, issuer, clientID, idToken string) (Person, error) {
	requests := &httpsOnly{transport: transport}
	provider, err := discover(ctx, requests, issuer)
	if err != nil {
		return Person{}, err
	}
	token, err := provider.Verifier(&oidc.Config{ClientID: clientID}).Verify(ctx, idToken)
	// The library does not tell a key that it could not fetch from a wrong signature.
	if failure := requests.failure.Load(); failure != nil {
		return Person{}, fmt.Errorf("%w: %w", ErrUnavailable, *failure)
	}
	if ctx.Err() != nil {
		return Person{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
	if err != nil {
		return Person{}, err
	}
	return personIn(token, clientID)
}

func personIn(token *oidc.IDToken, clientID string) (Person, error) {
	var claims struct {
		AuthorizedParty string   `json:"azp"`
		Groups          []string `json:"groups"`
	}
	if err := token.Claims(&claims); err != nil {
		return Person{}, fmt.Errorf("the claims cannot be read: %w", err)
	}
	switch {
	case token.Subject == "":
		return Person{}, errors.New("it has no subject")
	case claims.AuthorizedParty != "" && claims.AuthorizedParty != clientID,
		claims.AuthorizedParty == "" && len(token.Audience) > 1:
		return Person{}, fmt.Errorf("it was issued to %q, not to %q", claims.AuthorizedParty, clientID)
	case token.Nonce != "":
		// The device-code flow has no nonce, so this one belongs to another login.
		return Person{}, errors.New("it has a nonce, so it is not from a device-code login")
	}
	return Person{token.Subject, claims.Groups}, nil
}

func discover(ctx context.Context, requests *httpsOnly, issuer string) (*oidc.Provider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, &http.Client{Transport: requests, Timeout: requestTimeout}), issuer)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return provider, nil
}

// httpsOnly refuses the plain addresses that a provider's answer can name, and
// remembers a request that failed.
type httpsOnly struct {
	transport http.RoundTripper
	failure   atomic.Pointer[error]
}

func (h *httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := h.send(r)
	if err != nil {
		h.failure.Store(&err)
	} else if response.StatusCode >= http.StatusBadRequest {
		refused := fmt.Errorf("%s answered %s", r.URL.Redacted(), response.Status)
		h.failure.Store(&refused)
	}
	return response, err
}

func (h *httpsOnly) send(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, fmt.Errorf("%s is not https", r.URL.Redacted())
	}
	return h.transport.RoundTrip(r)
}

// LogIn runs the device-code flow and returns the ID token. It calls show with
// the address and the code, then waits until the person approves.
func LogIn(ctx context.Context, issuer, clientID string, show func(address, code string)) (string, error) {
	requests := &httpsOnly{transport: http.DefaultTransport}
	provider, err := discover(ctx, requests, issuer)
	if err != nil {
		return "", err
	}
	flow, err := deviceFlow(provider, clientID)
	if err != nil {
		return "", err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: requests, Timeout: requestTimeout})
	device, err := flow.DeviceAuth(ctx)
	if err != nil {
		return "", fmt.Errorf("the identity provider refused to start a login: %w", err)
	}
	if err := checkSafeToShow(flow, device); err != nil {
		return "", err
	}
	show(device.VerificationURI, device.UserCode)
	token, err := awaitApproval(ctx, flow, device)
	if err != nil {
		return "", explain(err)
	}
	idToken, ok := token.Extra("id_token").(string)
	if !ok {
		return "", errors.New("the identity provider gave no ID token")
	}
	return idToken, nil
}

func deviceFlow(provider *oidc.Provider, clientID string) (oauth2.Config, error) {
	var offered struct {
		Scopes []string `json:"scopes_supported"`
	}
	if err := provider.Claims(&offered); err != nil {
		return oauth2.Config{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	flow := oauth2.Config{ClientID: clientID, Endpoint: provider.Endpoint(), Scopes: []string{oidc.ScopeOpenID}}
	flow.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	if flow.Endpoint.DeviceAuthURL == "" {
		return oauth2.Config{}, errors.New("the identity provider does not offer the device-code flow")
	}
	// A provider without this scope can refuse a request for it.
	if len(offered.Scopes) == 0 || slices.Contains(offered.Scopes, "groups") {
		flow.Scopes = append(flow.Scopes, "groups")
	}
	return flow, nil
}

// checkSafeToShow also checks the token address, so that nobody approves a
// login that cannot finish.
func checkSafeToShow(flow oauth2.Config, device *oauth2.DeviceAuthResponse) error {
	for name, address := range map[string]string{"verification": device.VerificationURI, "token": flow.Endpoint.TokenURL} {
		if parsed, err := url.Parse(address); err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("the identity provider's %s address is %q, which is not an https address", name, address)
		}
	}
	if strings.ContainsFunc(device.UserCode, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return fmt.Errorf("the identity provider gave the code %q, which cannot be shown", device.UserCode)
	}
	return nil
}

func explain(err error) error {
	var refused *oauth2.RetrieveError
	switch {
	case errors.As(err, &refused) && refused.ErrorCode == "access_denied":
		return errors.New("the login was denied at the identity provider")
	case errors.As(err, &refused) && refused.ErrorCode == "expired_token", errors.Is(err, context.DeadlineExceeded):
		return errors.New("nobody approved the login in time")
	default:
		return fmt.Errorf("the login failed: %w", err)
	}
}

// awaitApproval keeps asking after a failure that can pass, because the person
// may be approving the login at that moment.
func awaitApproval(ctx context.Context, flow oauth2.Config, device *oauth2.DeviceAuthResponse) (*oauth2.Token, error) {
	if device.Expiry.IsZero() {
		device.Expiry = time.Now().Add(defaultExpiry)
	}
	for {
		token, err := flow.DeviceAccessToken(ctx, device)
		if err == nil || !canPass(err) || ctx.Err() != nil || !time.Now().Before(device.Expiry) {
			return token, err
		}
	}
}

func canPass(err error) bool {
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) {
		return refused.Response.StatusCode >= http.StatusInternalServerError
	}
	var lost *url.Error
	return errors.As(err, &lost)
}
