package test

import (
	"bytes"
	"context"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

type claims = map[string]any

func mapping(provider *harness.IdentityProvider) client.IdentityProviderSettings {
	return client.IdentityProviderSettings{
		Issuer: provider.URL, ClientId: harness.ClientID,
		AdminGroups: &[]string{"dns_admins"}, ReadOnlyGroups: &[]string{"family", "guests"},
	}
}

func startWithIdentityProvider(t *testing.T) (*harness.Node, *harness.IdentityProvider) {
	t.Helper()
	provider := harness.NewIdentityProvider(t)
	config := harness.NewConfig(t)
	config.Env = provider.Trust()
	node := harness.Start(t, config)
	response, err := node.AdminClient().CreateIdentityProviderWithResponse(t.Context(), mapping(provider))
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("setting the identity provider answered %s: %s", response.Status(), response.Body)
	}
	return node, provider
}

func replaceIdentityProvider(t *testing.T, node *harness.Node, settings client.IdentityProviderSettings) {
	t.Helper()
	response, err := node.AdminClient().ReplaceIdentityProviderWithResponse(t.Context(), settings)
	if err != nil || response.JSON200 == nil {
		t.Fatalf("replacing the identity provider answered %v, %v", response, err)
	}
}

func startSession(t *testing.T, node *harness.Node, idToken string) *client.CreateSessionResponse {
	t.Helper()
	response, err := node.Client().CreateSessionWithResponse(t.Context(), client.NewSession{IdToken: idToken})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func mustStartSession(t *testing.T, node *harness.Node, idToken string) client.CreatedSession {
	t.Helper()
	response := startSession(t, node, idToken)
	if response.JSON201 == nil {
		t.Fatalf("starting a session answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON201
}

func TestSessionHasTheRoleOfTheMappedGroups(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	for _, test := range []struct {
		groups []string
		role   string
		change int
	}{
		{[]string{"dns_admins"}, "admin", http.StatusNotFound},
		{[]string{"unmapped", "guests"}, "read-only", http.StatusForbidden},
		{[]string{"family", "dns_admins"}, "admin", http.StatusNotFound},
	} {
		started := time.Now()
		session := mustStartSession(t, node, provider.Token(claims{"sub": "stable-id", "email": "joe@home.example", "name": "Joe", "groups": test.groups}))
		if string(session.Role) != test.role || session.Subject != "stable-id" {
			t.Errorf("groups %q give %+v", test.groups, session)
		}
		if lifetime := session.ExpiresAt.Sub(started); lifetime < 7*time.Hour || lifetime > 9*time.Hour {
			t.Errorf("the session lasts %s", lifetime)
		}
		if !regexp.MustCompile(`^cadastre_session_[A-Z2-7]{26}$`).MatchString(session.Value) {
			t.Errorf("the value %q does not have the documented form", session.Value)
		}
		api := node.Client(harness.WithToken(session.Value))
		read, err := api.GetSessionWithResponse(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if read.JSON200 == nil || read.JSON200.Subject != "stable-id" || string(read.JSON200.Role) != test.role || strings.Contains(string(read.Body), session.Value) {
			t.Errorf("the session reads as %s: %s", read.Status(), read.Body)
		}
		if change, err := api.DeleteApiTokenWithResponse(t.Context(), "absent"); err != nil || change.StatusCode() != test.change {
			t.Errorf("with the role %s a change answered %v, %v", test.role, change, err)
		}
	}
}

func TestSomeoneInNoMappedGroupIsRefused(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	for name, test := range map[string]struct {
		groups any
		says   string
	}{
		"other groups": {[]string{"movies", "DNS_ADMINS"}, `\"movies\"`},
		"no groups":    {[]string{}, "no groups"},
		"no claim":     {nil, "no groups"},
	} {
		response := startSession(t, node, provider.Token(claims{"groups": test.groups}))
		if response.StatusCode() != http.StatusForbidden || !strings.Contains(string(response.Body), test.says) {
			t.Errorf("%s answered %s: %s", name, response.Status(), response.Body)
		}
	}
}

func TestInvalidIDTokenIsRefused(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	admin := func(others claims) claims {
		others["groups"] = []string{"dns_admins"}
		return others
	}
	unsigned := func() string {
		_, rest, _ := strings.Cut(provider.Token(admin(claims{})), ".")
		payload, _, _ := strings.Cut(rest, ".")
		return "eyJhbGciOiJub25lIn0." + payload + "."
	}
	for name, token := range map[string]string{
		"not a token":              "x",
		"no signature":             unsigned(),
		"signed by another key":    provider.ForgedToken(admin(claims{})),
		"another issuer":           provider.Token(admin(claims{"iss": "https://id.example.com"})),
		"another audience":         provider.Token(admin(claims{"aud": "grafana"})),
		"for another party":        provider.Token(admin(claims{"aud": []string{harness.ClientID, "grafana"}, "azp": "grafana"})),
		"many audiences, no party": provider.Token(admin(claims{"aud": []string{harness.ClientID, "grafana"}})),
		"expired":                  provider.Token(admin(claims{"exp": time.Now().Add(-time.Minute).Unix()})),
		"no expiry":                provider.Token(admin(claims{"exp": nil})),
		"not valid yet":            provider.Token(admin(claims{"nbf": time.Now().Add(time.Hour).Unix()})),
		"a nonce nobody asked for": provider.Token(admin(claims{"nonce": "from-a-browser-login"})),
		"no subject":               provider.Token(admin(claims{"sub": nil})),
		"groups that are no list":  provider.Token(claims{"groups": "dns_admins"}),
	} {
		response := startSession(t, node, token)
		if response.StatusCode() != http.StatusUnauthorized || response.ApplicationproblemJSON401 == nil {
			t.Errorf("%s answered %s: %s", name, response.Status(), response.Body)
		}
	}
	mustStartSession(t, node, provider.Token(admin(claims{"aud": []string{harness.ClientID, "grafana"}, "azp": harness.ClientID})))
}

func TestLoggingOutEndsTheSessionOnTheServer(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	reader := mustStartSession(t, node, provider.Token(claims{"groups": []string{"family"}}))
	other := mustStartSession(t, node, provider.Token(claims{"groups": []string{"family"}}))
	node.Restart()
	if code := statusCodeWith(t, node, reader.Value); code != http.StatusOK {
		t.Errorf("after a restart the session gets %d", code)
	}
	if response, err := node.Client(harness.WithToken(reader.Value)).DeleteSessionWithResponse(t.Context()); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("logging out answered %v, %v", response, err)
	}
	if code := statusCodeWith(t, node, reader.Value); code != http.StatusUnauthorized {
		t.Errorf("after the logout the session gets %d", code)
	}
	if code := statusCodeWith(t, node, other.Value); code != http.StatusOK {
		t.Errorf("the person's other session gets %d", code)
	}

	node.Stop()
	random := strings.TrimPrefix(other.Value, "cadastre_session_")
	err := filepath.WalkDir(node.Config.Path("data"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if bytes.Contains(content, []byte(random)) {
			t.Errorf("%s holds the session's value", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOtherCredentialsHaveNoSession(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	token := createToken(t, node, "tool", "read-only", inAnHour())
	for name, api := range map[string]*client.ClientWithResponses{"admin": node.AdminClient(), "token": node.Client(harness.WithToken(token.Value))} {
		read, err := api.GetSessionWithResponse(t.Context())
		if err != nil || read.StatusCode() != http.StatusNotFound {
			t.Errorf("%s: reading the session answered %v, %v", name, read, err)
		}
		end, err := api.DeleteSessionWithResponse(t.Context())
		if err != nil || end.StatusCode() != http.StatusNotFound {
			t.Errorf("%s: ending the session answered %v, %v", name, end, err)
		}
	}
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Errorf("the token then gets %d", code)
	}
}

func TestChangingTheIdentityProviderChangesItsSessionsAtOnce(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	login := func() string {
		t.Helper()
		return mustStartSession(t, node, provider.Token(claims{"groups": []string{"dns_admins"}})).Value
	}
	settings := mapping(provider)
	session := login()

	settings.AdminGroups, settings.ReadOnlyGroups = &[]string{"others"}, &[]string{"dns_admins"}
	replaceIdentityProvider(t, node, settings)
	read, err := node.Client(harness.WithToken(session)).GetSessionWithResponse(t.Context())
	if err != nil || read.JSON200 == nil || read.JSON200.Role != "read-only" {
		t.Errorf("after the group lost the admin role the session is %v, %v", read, err)
	}
	settings.ReadOnlyGroups = &[]string{}
	replaceIdentityProvider(t, node, settings)
	if code := statusCodeWith(t, node, session); code != http.StatusForbidden {
		t.Errorf("after the group lost its role the session gets %d", code)
	}
	if response, err := node.Client(harness.WithToken(session)).DeleteSessionWithResponse(t.Context()); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Errorf("without a role, logging out answered %v, %v", response, err)
	}
	replaceIdentityProvider(t, node, mapping(provider))
	if code := statusCodeWith(t, node, session); code != http.StatusUnauthorized {
		t.Errorf("after the logout and with a role again the session gets %d", code)
	}

	for what, change := range map[string]func(*client.IdentityProviderSettings){
		"client": func(s *client.IdentityProviderSettings) { s.ClientId = "another" },
		"issuer": func(s *client.IdentityProviderSettings) { s.Issuer = "https://id.example.com" },
	} {
		session = login()
		settings = mapping(provider)
		change(&settings)
		replaceIdentityProvider(t, node, settings)
		replaceIdentityProvider(t, node, mapping(provider))
		if code := statusCodeWith(t, node, session); code != http.StatusUnauthorized {
			t.Errorf("after another %s was set the session gets %d", what, code)
		}
	}

	session = login()
	if response, err := node.AdminClient().DeleteIdentityProviderWithResponse(t.Context()); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("deleting the identity provider answered %v, %v", response, err)
	}
	if code := statusCodeWith(t, node, session); code != http.StatusUnauthorized {
		t.Errorf("without an identity provider the session gets %d", code)
	}
	if response := startSession(t, node, provider.Token(claims{"groups": []string{"dns_admins"}})); response.StatusCode() != http.StatusNotFound {
		t.Errorf("without an identity provider a login answered %s: %s", response.Status(), response.Body)
	}
}

func TestIdentityProviderIsReadAsWrittenAndNotCreatedTwice(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	api := node.AdminClient()
	want := client.IdentityProvider{
		Id: "identity-provider", Issuer: provider.URL, ClientId: harness.ClientID,
		AdminGroups: &[]string{"dns_admins"}, ReadOnlyGroups: &[]string{"family", "guests"}, Owner: emergencyAdmin,
	}
	read, err := api.GetIdentityProviderWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if read.JSON200 == nil || describe(*read.JSON200) != describe(want) {
		t.Errorf("it reads as %s: %s", read.Status(), read.Body)
	}
	again, err := api.CreateIdentityProviderWithResponse(t.Context(), mapping(provider))
	if err != nil || again.StatusCode() != http.StatusConflict {
		t.Errorf("creating it again answered %v, %v", again, err)
	}
	login, err := node.Client().GetLoginWithResponse(t.Context())
	if err != nil || login.JSON200 == nil || *login.JSON200 != (client.Login{Issuer: provider.URL, ClientId: harness.ClientID}) {
		t.Errorf("what a login needs is %v, %v", login, err)
	}
}

func TestInvalidIdentityProviderIsRefused(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	valid := func() client.IdentityProviderSettings {
		return client.IdentityProviderSettings{Issuer: "https://id.example.com", ClientId: "cadastre", AdminGroups: &[]string{"a"}, ReadOnlyGroups: &[]string{"b"}}
	}
	for name, test := range map[string]struct {
		change   func(*client.IdentityProviderSettings)
		location string
	}{
		"http":                 {func(s *client.IdentityProviderSettings) { s.Issuer = "http://id.example.com" }, "issuer"},
		"no host":              {func(s *client.IdentityProviderSettings) { s.Issuer = "https:///x" }, "issuer"},
		"a query":              {func(s *client.IdentityProviderSettings) { s.Issuer += "?a=b" }, "issuer"},
		"a password":           {func(s *client.IdentityProviderSettings) { s.Issuer = "https://a:b@id.example.com" }, "issuer"},
		"extra colons":         {func(s *client.IdentityProviderSettings) { s.Issuer = "https://id.example.com:1:2" }, "issuer"},
		"a broken escape":      {func(s *client.IdentityProviderSettings) { s.Issuer += "/%zz" }, "issuer"},
		"a line break":         {func(s *client.IdentityProviderSettings) { s.Issuer += "\n" }, "issuer"},
		"a control character":  {func(s *client.IdentityProviderSettings) { s.AdminGroups = &[]string{"a\x7fb"} }, "admin_groups[0]"},
		"no client":            {func(s *client.IdentityProviderSettings) { s.ClientId = "" }, "client_id"},
		"no groups":            {func(s *client.IdentityProviderSettings) { s.AdminGroups, s.ReadOnlyGroups = nil, nil }, "admin_groups"},
		"an empty group":       {func(s *client.IdentityProviderSettings) { s.AdminGroups = &[]string{"a", ""} }, "admin_groups[1]"},
		"a group twice":        {func(s *client.IdentityProviderSettings) { s.AdminGroups = &[]string{"a", "a"} }, "admin_groups[1]"},
		"a group in two roles": {func(s *client.IdentityProviderSettings) { s.ReadOnlyGroups = &[]string{"a"} }, "read_only_groups[0]"},
	} {
		settings := valid()
		test.change(&settings)
		response, err := node.AdminClient().CreateIdentityProviderWithResponse(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(response.Body), `"body.`+test.location+`"`) {
			t.Errorf("%s answered %s: %s", name, response.Status(), response.Body)
		}
	}
	for _, code := range []func() (int, error){
		func() (int, error) {
			r, err := node.AdminClient().GetIdentityProviderWithResponse(t.Context())
			return r.StatusCode(), err
		},
		func() (int, error) {
			r, err := node.AdminClient().ReplaceIdentityProviderWithResponse(t.Context(), valid())
			return r.StatusCode(), err
		},
		func() (int, error) {
			r, err := node.AdminClient().DeleteIdentityProviderWithResponse(t.Context())
			return r.StatusCode(), err
		},
		func() (int, error) {
			r, err := node.Client().GetLoginWithResponse(t.Context())
			return r.StatusCode(), err
		},
	} {
		if got, err := code(); err != nil || got != http.StatusNotFound {
			t.Errorf("without an identity provider the answer is %d, %v", got, err)
		}
	}
}

func TestIssuerCanHaveAPortAndAPath(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	for _, issuer := range []string{
		"https://id", "https://id.example.com/", "https://id.example.com:8443/realms/home%20lab/", "https://192.0.2.1", "https://[2001:db8::1]:8443",
	} {
		settings := mapping(provider)
		settings.Issuer = issuer
		replaceIdentityProvider(t, node, settings)
	}
}

func TestLoginIsRefusedIfTheIdentityProviderChangesMeanwhile(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	idToken := provider.Token(claims{"groups": []string{"family"}})
	resume := provider.Stall()
	answers := make(chan *client.CreateSessionResponse, 1)
	go func() {
		response, err := node.Client().CreateSessionWithResponse(t.Context(), client.NewSession{IdToken: idToken})
		if err != nil {
			t.Error(err)
		}
		answers <- response
	}()
	provider.AwaitRequest()
	settings := mapping(provider)
	settings.ClientId = "another"
	replaceIdentityProvider(t, node, settings)
	resume()
	if got := <-answers; got != nil && (got.ApplicationproblemJSON409 == nil || got.JSON201 != nil) {
		t.Errorf("the login answered %s: %s", got.Status(), got.Body)
	}
}

func TestTroubleWithTheKeysIsNoForgery(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	idToken := provider.Token(claims{"groups": []string{"family"}})
	for _, trouble := range []struct {
		name  string
		start func()
	}{
		{"keys that cannot be read", provider.FailKeys},
		{"keys without TLS", provider.ServeKeysWithoutTLS},
	} {
		trouble.start()
		// More than the failures after which a forger has to wait.
		for range 7 {
			if response := startSession(t, node, idToken); response.StatusCode() != http.StatusServiceUnavailable {
				t.Fatalf("%s: a login answered %s: %s", trouble.name, response.Status(), response.Body)
			}
		}
	}
}

func TestIdentityProviderInTroubleStopsOnlyNewLogins(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	token := createToken(t, node, "tool", "admin", inAnHour())
	session := mustStartSession(t, node, provider.Token(claims{"groups": []string{"family"}}))
	idToken := provider.Token(claims{"groups": []string{"family"}})
	requireTheRestWorks := func(when string) {
		t.Helper()
		if admin, err := node.AdminClient().GetStatusWithResponse(t.Context()); err != nil || admin.StatusCode() != http.StatusOK {
			t.Errorf("%s the emergency admin gets %v, %v", when, admin, err)
		}
		for name, value := range map[string]string{"token": token.Value, "session": session.Value} {
			if code := statusCodeWith(t, node, value); code != http.StatusOK {
				t.Errorf("%s the %s gets %d", when, name, code)
			}
		}
		if got := ask(t, node, "udp", question{name: "home.example.", recordType: dnsmessage.TypeA}); got.RCode != dnsmessage.RCodeRefused {
			t.Errorf("%s DNS answers %v", when, got.RCode)
		}
	}

	resume := provider.Stall()
	stalled := make(chan int)
	go func() {
		response, err := node.Client().CreateSessionWithResponse(t.Context(), client.NewSession{IdToken: idToken})
		if err != nil {
			stalled <- 0
			return
		}
		stalled <- response.StatusCode()
	}()
	provider.AwaitRequest()
	requireTheRestWorks("while a login waits for the identity provider")
	resume()
	if code := <-stalled; code != http.StatusCreated {
		t.Errorf("the login that waited got %d", code)
	}

	provider.Close()
	if response := startSession(t, node, idToken); response.StatusCode() != http.StatusServiceUnavailable || strings.Contains(string(response.Body), "127.0.0.1") {
		t.Errorf("without the identity provider a login answered %s: %s", response.Status(), response.Body)
	}
	requireTheRestWorks("without the identity provider")
	node.Restart()
	requireTheRestWorks("after a restart without the identity provider")
}

func TestForgedIDTokensAreDelayedAndNothingElseIs(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	token := createToken(t, node, "tool", "admin", inAnHour())
	for range 10 {
		if response := startSession(t, node, "x"); response.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("something that is no token answered %s: %s", response.Status(), response.Body)
		}
	}
	forged := provider.ForgedToken(claims{"groups": []string{"dns_admins"}})
	for try := 1; ; try++ {
		response := startSession(t, node, forged)
		if response.ApplicationproblemJSON429 != nil && response.HTTPResponse.Header.Get("Retry-After") != "" {
			break
		}
		if response.StatusCode() != http.StatusUnauthorized || try > 5 {
			t.Fatalf("forged token %d answered %s: %s", try, response.Status(), response.Body)
		}
	}
	if admin, err := node.AdminClient().GetStatusWithResponse(t.Context()); err != nil || admin.StatusCode() != http.StatusOK {
		t.Errorf("during the delay the emergency admin gets %v, %v", admin, err)
	}
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Errorf("during the delay a token gets %d", code)
	}
}

func TestSomeoneKeepsOnlyTheirNewestSessions(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	other := mustStartSession(t, node, provider.Token(claims{"sub": "other", "groups": []string{"family"}}))
	idToken := provider.Token(claims{"groups": []string{"family"}})
	var values []string
	for range 11 {
		values = append(values, mustStartSession(t, node, idToken).Value)
	}
	working := 0
	for _, value := range values {
		if statusCodeWith(t, node, value) == http.StatusOK {
			working++
		}
	}
	if working != 10 || statusCodeWith(t, node, values[10]) != http.StatusOK {
		t.Errorf("%d of 11 sessions work", working)
	}
	if code := statusCodeWith(t, node, other.Value); code != http.StatusOK {
		t.Errorf("someone else's session gets %d", code)
	}
}

func TestForgerWhoHangsUpIsDelayedToo(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	forged := provider.ForgedToken(claims{"groups": []string{"dns_admins"}})
	for range 5 {
		resume := provider.Stall()
		ctx, hangUp := context.WithCancel(t.Context())
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			node.Client().CreateSessionWithResponse(ctx, client.NewSession{IdToken: forged})
		}()
		provider.AwaitRequest()
		hangUp()
		<-gone
		// The node needs a moment to notice.
		time.Sleep(100 * time.Millisecond)
		resume()
		// The check goes on, and asks for the keys.
		provider.AwaitRequest()
	}
	if response := startSession(t, node, forged); response.StatusCode() != http.StatusTooManyRequests {
		t.Errorf("after five forged tokens another one answered %s: %s", response.Status(), response.Body)
	}
}

// The identity provider is often in a zone that only Cadastre knows.
func TestNodeFindsTheIdentityProviderInItsOwnZones(t *testing.T) {
	t.Parallel()
	provider := harness.NewIdentityProvider(t)
	provider.URL = strings.Replace(provider.URL, "127.0.0.1", "example.com", 1)
	config := harness.NewConfig(t)
	config.Env = provider.Trust()
	node := harness.Start(t, config)
	if created, err := node.AdminClient().CreateIdentityProviderWithResponse(t.Context(), mapping(provider)); err != nil || created.JSON201 == nil {
		t.Fatalf("setting the identity provider: %v, %s", err, created.Body)
	}
	token := provider.Token(claims{"groups": []string{"dns_admins"}})
	if refused := startSession(t, node, token); refused.StatusCode() != http.StatusServiceUnavailable {
		t.Errorf("without the zone, a login answers %s: %s", refused.Status(), refused.Body)
	}
	node.RequireLogged("example.com has no address")
	zone := createZone(t, node, client.ZoneSettings{Name: "example.com"})
	createRecordSet(t, node, zone.Id, recordSet("example.com", "A", 60, "127.0.0.1"))
	mustStartSession(t, node, token)
}
