package test

import (
	"bytes"
	"encoding/base64"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func listUpdateKeys(t *testing.T, node *harness.Node) ([]client.UpdateKey, string) {
	t.Helper()
	response, err := node.AdminClient().ListUpdateKeysWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("listing update keys answered %s: %s", response.Status(), response.Body)
	}
	return response.JSON200.UpdateKeys, string(response.Body)
}

func requireNowhere(t *testing.T, dir string, secrets ...[]byte) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		for _, secret := range secrets {
			if bytes.Contains(content, secret) {
				t.Errorf("%s holds the secret %q", path, secret)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpdateKeySecretIsNeverShownAndIsEncryptedOnDisk(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	createZone(t, node, client.ZoneSettings{Name: "home.example"})
	plain := []byte("a secret that is easy to find on disk")
	secret := base64.StdEncoding.EncodeToString(plain)
	wanted := client.NewUpdateKey{Name: "External-DNS.", Zones: []string{"home.example"}, Types: &[]string{"A"}, Secret: secret}
	response, err := node.AdminClient().CreateUpdateKeyWithResponse(t.Context(), wanted)
	if err != nil || response.JSON201 == nil {
		t.Fatalf("creating the key: %v, %s", err, response.Body)
	}
	created := *response.JSON201
	want := client.UpdateKey{
		Id: created.Id, Name: "External-DNS.", Algorithm: new(client.UpdateKeyAlgorithm("hmac-sha256")), Zones: []string{"home.example"},
		Types: &[]string{"A"}, ZoneTransfers: new(false), SecretVersion: 1, Owner: emergencyAdmin,
	}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("the created key is %s, want %s", describe(created), describe(want))
	}
	read, err := node.AdminClient().GetUpdateKeyWithResponse(t.Context(), created.Id)
	if err != nil || read.JSON200 == nil || !reflect.DeepEqual(*read.JSON200, want) {
		t.Fatalf("the key reads as %v, %s", err, read.Body)
	}
	keys, listed := listUpdateKeys(t, node)
	if !reflect.DeepEqual(keys, []client.UpdateKey{want}) {
		t.Errorf("the keys are %s", listed)
	}
	for _, body := range []string{string(response.Body), string(read.Body), listed} {
		if strings.Contains(body, secret) || strings.Contains(body, "secret\"") {
			t.Errorf("an answer has the secret: %s", body)
		}
	}
	requireStatus(t, "a wrong secret", http.StatusUnprocessableEntity, "body.secret")(node.AdminClient().CreateUpdateKeyWithResponse(t.Context(),
		client.NewUpdateKey{Name: "x", Zones: []string{"home.example"}, Secret: "not base64: " + secret}))

	node.Restart()
	signerOf("external-dns", "hmac-sha256", secret).update(t, node, "after a restart", updateOf("home.example", addA("www.home.example", 1)), codeSuccess)
	if log := node.StopAndReadLog(); strings.Contains(log, secret) || strings.Contains(log, string(plain)) {
		t.Error("the log has the secret")
	}
	requireNowhere(t, node.Config.Path("data"), plain, []byte(secret))
}

func TestNodeWithTheWrongEncryptionKeyDoesNotStart(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	node := harness.Start(t, config)
	key, _ := createUpdateKey(t, node, client.NewUpdateKey{Name: "external-dns", Zones: []string{"home.example"}})
	node.Stop()
	right, err := os.ReadFile(config.Path("encryption.key"))
	if err != nil {
		t.Fatal(err)
	}
	config.WriteFile(t, "encryption.key", testSecret(9)+"\n")
	result := harness.Run(t, "", "serve", "-bootstrap", config.Write(t))
	if result.Code != 1 || !strings.Contains(result.Stderr, "cadastre: encryption_key_file: ") || !strings.Contains(result.Stderr, "external-dns") {
		t.Errorf("exit code %d: %s", result.Code, result.Stderr)
	}
	if strings.Contains(result.Stderr, "node ready") || strings.Contains(result.Stderr, testSecret(9)) {
		t.Errorf("the log is %s", result.Stderr)
	}
	config.WriteFile(t, "encryption.key", string(right))
	node = harness.Start(t, config)
	if keys, _ := listUpdateKeys(t, node); !reflect.DeepEqual(keys, []client.UpdateKey{key}) {
		t.Errorf("with the right key again, the update keys are %s", describe(keys))
	}

	// Without a secret on disk, the encryption key can change.
	requireStatus(t, "deleting the key", http.StatusNoContent, "")(node.AdminClient().DeleteUpdateKeyWithResponse(t.Context(), key.Id))
	node.Stop()
	config.WriteFile(t, "encryption.key", testSecret(9)+"\n")
	harness.Start(t, config)
}

func TestUpdateKeyChangesTakeEffectAtOnce(t *testing.T) {
	t.Parallel()
	node, zone, _ := startWithKey(t)
	api, ctx := node.AdminClient(), t.Context()
	settings := client.ChangedUpdateKey{Name: "external-dns", Algorithm: new(client.ChangedUpdateKeyAlgorithm("hmac-sha256")), Zones: []string{"home.example"}}
	keys, _ := listUpdateKeys(t, node)
	id := keys[0].Id
	replace := func(what string, version int64) {
		t.Helper()
		response, err := api.ReplaceUpdateKeyWithResponse(ctx, id, settings)
		if err != nil || response.JSON200 == nil {
			t.Fatalf("%s: %v, %s", what, err, response.Body)
		}
		if response.JSON200.SecretVersion != version {
			t.Errorf("%s: the secret has version %d, want %d", what, response.JSON200.SecretVersion, version)
		}
	}
	old, renewed := signerOf("external-dns", "hmac-sha256", testSecret(1)), signerOf("external-dns", "hmac-sha256", testSecret(2))
	try := func(s signer, name string, code, signatureCode int) {
		t.Helper()
		if got := s.send(t, node, "udp", updateOf("home.example", addA(name, 1))); got.code != code || got.signatureCode != signatureCode {
			t.Errorf("updating %s answered %+v", name, got)
		}
	}

	replace("the same settings without a secret", 1)
	settings.Secret = new(testSecret(1))
	replace("the same secret", 1)
	try(old, "a.home.example", codeSuccess, 0)
	settings.Secret = new(testSecret(2))
	replace("a new secret", 2)
	try(old, "b.home.example", codeNotAuth, codeBadSig)
	try(renewed, "b.home.example", codeSuccess, 0)

	settings.Secret, settings.Names = nil, &[]string{"c.home.example"}
	replace("a limit", 2)
	try(renewed, "d.home.example", codeRefused, 0)
	try(renewed, "c.home.example", codeSuccess, 0)

	settings.Name, settings.Names = "Renamed", nil
	replace("a new name", 2)
	try(renewed, "e.home.example", codeNotAuth, codeBadKey)
	renewed.name = "renamed"
	try(renewed, "a.home.example", codeSuccess, 0)
	for _, set := range listRecordSets(t, node, zone.Id) {
		requireOwner(t, set.Name, set.Owner, keyOwner("renamed"))
	}

	requireStatus(t, "deleting the key", http.StatusNoContent, "")(api.DeleteUpdateKeyWithResponse(ctx, id))
	try(renewed, "a.home.example", codeNotAuth, codeBadKey)
	_, again := createUpdateKey(t, node, client.NewUpdateKey{Name: "RENAMED", Zones: []string{"home.example"}, Secret: testSecret(3)})
	try(again, "a.home.example", codeSuccess, 0)
}

func TestInvalidUpdateKeyIsRefused(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	home := []string{"home.example"}
	secretOf := func(size int) string { return base64.StdEncoding.EncodeToString(make([]byte, size)) }
	for name, test := range map[string]struct {
		key      client.NewUpdateKey
		location string
	}{
		"no name":                   {client.NewUpdateKey{Zones: home}, "body.name"},
		"a space in the name":       {client.NewUpdateKey{Name: "a b", Zones: home}, "body.name"},
		"a name that DNS cannot":    {client.NewUpdateKey{Name: strings.Repeat("a", 64), Zones: home}, "body.name"},
		"MD5":                       {client.NewUpdateKey{Name: "k", Zones: home, Algorithm: new(client.NewUpdateKeyAlgorithm("hmac-md5"))}, "body.algorithm"},
		"SHA-1":                     {client.NewUpdateKey{Name: "k", Zones: home, Algorithm: new(client.NewUpdateKeyAlgorithm("hmac-sha1"))}, "body.algorithm"},
		"a short secret":            {client.NewUpdateKey{Name: "k", Zones: home, Secret: secretOf(15)}, "body.secret"},
		"a long secret":             {client.NewUpdateKey{Name: "k", Zones: home, Secret: secretOf(513)}, "body.secret"},
		"no zones":                  {client.NewUpdateKey{Name: "k", Zones: []string{}}, "body.zones"},
		"a wrong zone":              {client.NewUpdateKey{Name: "k", Zones: []string{"home.example", "a..b"}}, "body.zones[1]"},
		"a zone twice":              {client.NewUpdateKey{Name: "k", Zones: []string{"home.example", "HOME.example."}}, "body.zones[1]"},
		"no names":                  {client.NewUpdateKey{Name: "k", Zones: home, Names: &[]string{}}, "body.names"},
		"a name outside the zones":  {client.NewUpdateKey{Name: "k", Zones: home, Names: &[]string{"www.lab.example"}}, "body.names[0]"},
		"a * in the middle":         {client.NewUpdateKey{Name: "k", Zones: home, Names: &[]string{"a.*.home.example"}}, "body.names[0]"},
		"a * in a label":            {client.NewUpdateKey{Name: "k", Zones: home, Names: &[]string{"a*.home.example"}}, "body.names[0]"},
		"no types":                  {client.NewUpdateKey{Name: "k", Zones: home, Types: &[]string{}}, "body.types"},
		"an unknown type":           {client.NewUpdateKey{Name: "k", Zones: home, Types: &[]string{"A", "FUTURE"}}, "body.types[1]"},
		"a type that no zone holds": {client.NewUpdateKey{Name: "k", Zones: home, Types: &[]string{"SOA"}}, "body.types[0]"},
	} {
		if test.key.Secret == "" {
			test.key.Secret = testSecret(1)
		}
		requireStatus(t, name, http.StatusUnprocessableEntity, `"`+test.location+`"`)(node.AdminClient().CreateUpdateKeyWithResponse(t.Context(), test.key))
	}
	if keys, _ := listUpdateKeys(t, node); len(keys) != 0 {
		t.Errorf("there are update keys: %s", describe(keys))
	}
	allowed := client.NewUpdateKey{Name: "k", Zones: home, Names: &[]string{"*.home.example", "*.example", "home.example"}, Secret: secretOf(16)}
	createUpdateKey(t, node, allowed)
}

func TestUpdateKeyHasAnOwnerAndIsNotCreatedTwice(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	owner, other, ctx := writer(t, node, "opentofu"), writer(t, node, "script"), t.Context()
	wanted := client.NewUpdateKey{Name: "dhcp", Zones: []string{"home.example"}, Secret: testSecret(1)}
	created, err := owner.CreateUpdateKeyWithResponse(ctx, wanted)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the key: %v, %s", err, created.Body)
	}
	id := created.JSON201.Id
	requireStatus(t, "repeating the creation", http.StatusOK, id)(owner.CreateUpdateKeyWithResponse(ctx, wanted))
	requireStatus(t, "another's creation", http.StatusConflict, id)(other.CreateUpdateKeyWithResponse(ctx, wanted))
	another := wanted
	another.Secret = testSecret(2)
	requireStatus(t, "a creation with another secret", http.StatusConflict, id)(owner.CreateUpdateKeyWithResponse(ctx, another))
	another.Name = "other"
	requireStatus(t, "another key", http.StatusCreated, "")(owner.CreateUpdateKeyWithResponse(ctx, another))

	change := client.ChangedUpdateKey{Name: "other", Zones: wanted.Zones}
	requireStatus(t, "a name that is taken", http.StatusConflict, `body.name`)(owner.ReplaceUpdateKeyWithResponse(ctx, id, change))
	change.Name = "dhcp"
	requireStatus(t, "another's change", http.StatusConflict, `belongs to the API token "opentofu"`)(other.ReplaceUpdateKeyWithResponse(ctx, id, change))
	requireStatus(t, "another's deletion", http.StatusConflict, "urn:cadastre:problem:not-owner")(other.DeleteUpdateKeyWithResponse(ctx, id))
	requireStatus(t, "a takeover", http.StatusOK, `"script"`)(other.TakeOverUpdateKeyWithResponse(ctx, id))
	requireStatus(t, "a deletion after it", http.StatusNoContent, "")(other.DeleteUpdateKeyWithResponse(ctx, id))
	requireStatus(t, "reading a deleted key", http.StatusNotFound, id)(owner.GetUpdateKeyWithResponse(ctx, id))
	readOnly := node.Client(harness.WithToken(createToken(t, node, "reader", "read-only", inAnHour()).Value))
	requireStatus(t, "a creation with a read-only token", http.StatusForbidden, "")(readOnly.CreateUpdateKeyWithResponse(ctx, wanted))
}
