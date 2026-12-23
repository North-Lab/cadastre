package test

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// shortly is an expiry to wait for, with time for a slow machine to create the token.
const shortly = 5 * time.Second

func inAnHour() string { return time.Now().Add(time.Hour).Format(time.RFC3339) }

func createToken(t *testing.T, node *harness.Node, name string, role client.APITokenSettingsRole, expiresAt string) client.CreatedAPIToken {
	t.Helper()
	response, err := node.AdminClient().CreateApiTokenWithResponse(t.Context(), client.APITokenSettings{Name: name, Role: role, ExpiresAt: expiresAt})
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON201 == nil {
		t.Fatalf("creating a token answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON201
}

func listTokens(t *testing.T, node *harness.Node) ([]client.APIToken, string) {
	t.Helper()
	response, err := node.AdminClient().ListApiTokensWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing tokens answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.Tokens, string(response.Body)
}

func statusCodeWith(t *testing.T, node *harness.Node, token string) int {
	t.Helper()
	response, err := node.Client(harness.WithToken(token)).GetStatusWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode()
}

func TestTokenValueIsShownOnceAndStoredOnlyAsAHash(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	expiry := "2999-01-02T03:04:05.60+02:00"
	created := createToken(t, node, "OpenTofu", "admin", expiry)
	if !regexp.MustCompile(`^cadastre_[A-Z2-7]{26}$`).MatchString(created.Value) {
		t.Errorf("the value %q does not have the documented form", created.Value)
	}
	want := client.APIToken{Id: created.Id, Name: "OpenTofu", Role: "admin", ExpiresAt: expiry, Owner: emergencyAdmin}

	read, err := node.AdminClient().GetApiTokenWithResponse(t.Context(), created.Id)
	if err != nil {
		t.Fatal(err)
	}
	if read.JSON200 == nil || !reflect.DeepEqual(*read.JSON200, want) {
		t.Errorf("the token reads as %s: %s", read.Status(), read.Body)
	}
	list, listed := listTokens(t, node)
	if !reflect.DeepEqual(list, []client.APIToken{want}) {
		t.Errorf("the tokens are %+v, want %+v", list, want)
	}
	random := strings.TrimPrefix(created.Value, "cadastre_")
	if strings.Contains(string(read.Body)+listed, random) {
		t.Error("the API shows the value again")
	}

	node.Restart()
	if code := statusCodeWith(t, node, created.Value); code != http.StatusOK {
		t.Errorf("after a restart the token gets %d", code)
	}
	node.Stop()
	err = filepath.WalkDir(node.Config.Path("data"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if bytes.Contains(content, []byte(random)) {
			t.Errorf("%s holds the value", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTokenIsNotCreatedTwice(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	api := node.AdminClient()
	settings := client.APITokenSettings{Name: "tool", Role: "admin", ExpiresAt: inAnHour()}
	first := createToken(t, node, settings.Name, settings.Role, settings.ExpiresAt)
	again, err := api.CreateApiTokenWithResponse(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	if again.ApplicationproblemJSON409 == nil || !strings.Contains(string(again.Body), first.Id) {
		t.Errorf("repeating a creation answered %s: %s", again.Status(), again.Body)
	}
	if code := statusCodeWith(t, node, first.Value); code != http.StatusOK {
		t.Errorf("the first token then gets %d", code)
	}
}

func TestInvalidTokenIsRefused(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	for name, test := range map[string]struct {
		settings client.APITokenSettings
		location string
	}{
		"no name":              {client.APITokenSettings{Role: "admin", ExpiresAt: inAnHour()}, "body.name"},
		"a line break in name": {client.APITokenSettings{Name: "a\nb", Role: "admin", ExpiresAt: inAnHour()}, "body.name"},
		"a name too long":      {client.APITokenSettings{Name: strings.Repeat("a", 101), Role: "admin", ExpiresAt: inAnHour()}, "body.name"},
		"a leading space":      {client.APITokenSettings{Name: " a", Role: "admin", ExpiresAt: inAnHour()}, "body.name"},
		"a trailing space":     {client.APITokenSettings{Name: "a ", Role: "admin", ExpiresAt: inAnHour()}, "body.name"},
		"unknown role":         {client.APITokenSettings{Name: "a", Role: "root", ExpiresAt: inAnHour()}, "body.role"},
		"no time":              {client.APITokenSettings{Name: "a", Role: "admin", ExpiresAt: "tomorrow"}, "body.expires_at"},
		"a time in the past":   {client.APITokenSettings{Name: "a", Role: "admin", ExpiresAt: "2020-01-01T00:00:00Z"}, "body.expires_at"},
		"an hour of one digit": {client.APITokenSettings{Name: "a", Role: "admin", ExpiresAt: "2999-01-01T1:00:00Z"}, "body.expires_at"},
		"a comma in a time":    {client.APITokenSettings{Name: "a", Role: "admin", ExpiresAt: "2999-01-01T01:00:00,5Z"}, "body.expires_at"},
	} {
		response, err := node.AdminClient().CreateApiTokenWithResponse(t.Context(), test.settings)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(response.Body), `"`+test.location+`"`) {
			t.Errorf("%s answered %s: %s", name, response.Status(), response.Body)
		}
	}
	if tokens, _ := listTokens(t, node); len(tokens) != 0 {
		t.Errorf("there are tokens: %+v", tokens)
	}
	createToken(t, node, strings.Repeat("é", 100), "admin", inAnHour())
}

func TestRevokedTokenStopsWorkingAtOnce(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	token := createToken(t, node, "tool", "read-only", inAnHour())
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Fatalf("the token gets %d", code)
	}
	if response, err := node.AdminClient().DeleteApiTokenWithResponse(t.Context(), token.Id); err != nil || response.StatusCode() != http.StatusNoContent {
		t.Fatalf("revoking answered %v, %v", response, err)
	}
	if code := statusCodeWith(t, node, token.Value); code != http.StatusUnauthorized {
		t.Errorf("the revoked token gets %d", code)
	}
	node.Restart()
	if code := statusCodeWith(t, node, token.Value); code != http.StatusUnauthorized {
		t.Errorf("after a restart the revoked token gets %d", code)
	}
}

func TestTokenStopsWorkingWhenItExpires(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	expiry := time.Now().Add(shortly)
	token := createToken(t, node, "tool", "admin", expiry.Format(time.RFC3339Nano))
	worked := false
	for {
		asked := time.Now()
		code := statusCodeWith(t, node, token.Value)
		answered := time.Now()
		switch {
		case code == http.StatusOK && asked.Before(expiry):
			worked = true
		case code == http.StatusUnauthorized && !answered.Before(expiry):
			if !worked {
				t.Error("the token never worked")
			}
			return
		default:
			t.Fatalf("asked %s before the expiry, the token got %d", expiry.Sub(asked), code)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReplacedTokenKeepsItsValueAndGetsTheNewSettings(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	token := createToken(t, node, "tool", "admin", inAnHour())
	createToken(t, node, "other", "admin", inAnHour())
	replace := func(id string, settings client.APITokenSettings) *client.ReplaceApiTokenResponse {
		t.Helper()
		response, err := node.AdminClient().ReplaceApiTokenWithResponse(t.Context(), id, settings)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	settings := client.APITokenSettings{Name: "dashboard", Role: "read-only", ExpiresAt: "2999-01-01T00:00:00Z"}
	want := client.APIToken{Id: token.Id, Name: "dashboard", Role: "read-only", ExpiresAt: "2999-01-01T00:00:00Z", Owner: emergencyAdmin}
	for range 2 {
		if got := replace(token.Id, settings); got.JSON200 == nil || !reflect.DeepEqual(*got.JSON200, want) {
			t.Errorf("replacing answered %s: %s", got.Status(), got.Body)
		}
	}
	response, err := node.Client(harness.WithToken(token.Value)).DeleteApiTokenWithResponse(t.Context(), token.Id)
	if err != nil || response.StatusCode() != http.StatusForbidden {
		t.Errorf("a token that became read-only changed something: %v, %v", response, err)
	}

	settings.Name = "other"
	if got := replace(token.Id, settings); got.StatusCode() != http.StatusConflict {
		t.Errorf("taking another token's name answered %s: %s", got.Status(), got.Body)
	}
	if got := replace("absent", settings); got.StatusCode() != http.StatusNotFound {
		t.Errorf("replacing no token answered %s: %s", got.Status(), got.Body)
	}
	settings.Name, settings.ExpiresAt = "dashboard", "2020-01-01T00:00:00Z"
	if got := replace(token.Id, settings); got.StatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(got.Body), `"body.expires_at"`) {
		t.Errorf("moving the expiry to the past answered %s: %s", got.Status(), got.Body)
	}
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Errorf("after that the token gets %d", code)
	}
}

func TestExpiredTokenCanBeRenamedAndExtended(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	expiry := time.Now().Add(shortly).Format(time.RFC3339Nano)
	token := createToken(t, node, "tool", "admin", expiry)
	for statusCodeWith(t, node, token.Value) != http.StatusUnauthorized {
		time.Sleep(20 * time.Millisecond)
	}
	for _, test := range []struct {
		settings client.APITokenSettings
		code     int
	}{
		{client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: expiry}, http.StatusUnauthorized},
		{client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: inAnHour()}, http.StatusOK},
	} {
		response, err := node.AdminClient().ReplaceApiTokenWithResponse(t.Context(), token.Id, test.settings)
		if err != nil || response.JSON200 == nil {
			t.Fatalf("replacing answered %v, %v", response, err)
		}
		if code := statusCodeWith(t, node, token.Value); code != test.code {
			t.Errorf("with %+v the token gets %d", test.settings, code)
		}
	}
}

// The operations come from the document that is generated from the API's code,
// so a new operation is in this test without a change here.
func TestEveryOperationChecksTheRole(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	admin := createToken(t, node, "admin", "admin", inAnHour()).Value
	readOnly := createToken(t, node, "read-only", "read-only", inAnHour()).Value

	text, err := os.ReadFile("../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]struct {
			OperationID string                `yaml:"operationId"`
			Security    []map[string][]string `yaml:"security"`
			Responses   map[string]any        `yaml:"responses"`
		}
	}
	if err := yaml.Unmarshal(text, &document); err != nil {
		t.Fatal(err)
	}
	public := map[string]bool{"get-health": true, "get-version": true, "get-login": true, "create-session": true}
	everyRole := map[string]bool{"delete-session": true}
	pathParameter := regexp.MustCompile(`\{[^}]*\}`)
	web := node.HTTPClient()
	ask := func(method, path, token string) int {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, node.URL()+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := web.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		io.Copy(io.Discard, response.Body)
		return response.StatusCode
	}
	refused := func(code int) bool { return code == http.StatusUnauthorized || code == http.StatusForbidden }

	checked := 0
	for path, operations := range document.Paths {
		path = pathParameter.ReplaceAllString(path, "absent")
		for method, operation := range operations {
			method = strings.ToUpper(method)
			checked++
			withNone, withReadOnly, withAdmin := ask(method, path, ""), ask(method, path, readOnly), ask(method, path, admin)
			if public[operation.OperationID] {
				if refused(withNone) || refused(withReadOnly) || refused(withAdmin) {
					t.Errorf("%s: no token gets %d, read-only %d, admin %d", operation.OperationID, withNone, withReadOnly, withAdmin)
				}
				continue
			}
			if withNone != http.StatusUnauthorized || refused(withAdmin) {
				t.Errorf("%s: no token gets %d, admin %d", operation.OperationID, withNone, withAdmin)
			}
			needsNoAdmin := method == http.MethodGet || everyRole[operation.OperationID]
			if needsNoAdmin && refused(withReadOnly) || !needsNoAdmin && withReadOnly != http.StatusForbidden {
				t.Errorf("%s: a read-only token gets %d", operation.OperationID, withReadOnly)
			}
			if _, documented := operation.Responses["403"]; documented == everyRole[operation.OperationID] {
				t.Errorf("%s: 403 documented: %v", operation.OperationID, documented)
			}
			if len(operation.Security) != 3 {
				t.Errorf("%s: documented credentials %v", operation.OperationID, operation.Security)
			}
		}
	}
	if checked < 15 {
		t.Errorf("the document has only %d operations", checked)
	}
	for _, unknown := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		if code := ask(unknown, "/v1/unknown", readOnly); code != http.StatusForbidden {
			t.Errorf("%s of an unknown path with a read-only token got %d", unknown, code)
		}
	}
}

func TestFailedLoginsAreDelayedAndTokensAreNot(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	token := createToken(t, node, "tool", "admin", inAnHour())
	for try := 1; ; try++ {
		response, err := node.Client(harness.WithPassword(harness.AdminUser, "guess")).GetStatusWithResponse(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if response.ApplicationproblemJSON429 != nil && response.HTTPResponse.Header.Get("Retry-After") != "" {
			break
		}
		if response.StatusCode() != http.StatusUnauthorized || try > 5 {
			t.Fatalf("wrong password %d answered %s: %s", try, response.Status(), response.Body)
		}
	}
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Errorf("during the delay a token gets %d", code)
	}
}
