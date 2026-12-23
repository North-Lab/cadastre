package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

var emergencyAdmin = &client.Owner{Kind: "emergency-admin", Name: harness.AdminUser}

func tokenOwner(name string) *client.Owner { return &client.Owner{Kind: "api-token", Name: name} }

func requireOwner(t *testing.T, what string, got, want *client.Owner) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the owner of %s is %s, want %s", what, describe(got), describe(want))
	}
}

// writer creates an admin token and returns a client that uses it.
func writer(t *testing.T, node *harness.Node, name string) *client.ClientWithResponses {
	t.Helper()
	return node.Client(harness.WithToken(createToken(t, node, name, "admin", inAnHour()).Value))
}

type answer interface {
	StatusCode() int
	GetBody() []byte
}

// requireStatus takes a request's results, so that a request fits on one line.
func requireStatus(t *testing.T, what string, code int, reason string) func(answer, error) {
	return func(got answer, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if body := string(got.GetBody()); got.StatusCode() != code || !strings.Contains(strings.ReplaceAll(body, `\"`, `"`), reason) {
			t.Errorf("%s answered %d: %s, want %d and %q", what, got.StatusCode(), body, code, reason)
		}
	}
}

func TestCreatorOwnsWhatItCreatesAndEveryReadShowsIt(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	externalDNS := writer(t, node, "external-dns")
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	created, err := externalDNS.CreateRecordSetWithResponse(t.Context(), zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	if err != nil || created.JSON201 == nil {
		t.Fatalf("another writer cannot add to the zone: %v, %s", err, created.Body)
	}
	set := *created.JSON201

	check := func(when string) {
		t.Helper()
		api := node.AdminClient()
		requireOwner(t, "the created zone "+when, zone.Owner, emergencyAdmin)
		requireOwner(t, "the created record set "+when, set.Owner, tokenOwner("external-dns"))
		if got, err := api.GetZoneWithResponse(t.Context(), zone.Id); err != nil || got.JSON200 == nil {
			t.Errorf("reading the zone: %v", err)
		} else {
			requireOwner(t, "the zone "+when, got.JSON200.Owner, emergencyAdmin)
		}
		if got, err := api.GetRecordSetWithResponse(t.Context(), zone.Id, set.Id); err != nil || got.JSON200 == nil {
			t.Errorf("reading the record set: %v", err)
		} else {
			requireOwner(t, "the record set "+when, got.JSON200.Owner, tokenOwner("external-dns"))
		}
		requireOwner(t, "the listed zone "+when, listZones(t, node)[0].Owner, emergencyAdmin)
		requireOwner(t, "the listed record set "+when, listRecordSets(t, node, zone.Id)[0].Owner, tokenOwner("external-dns"))
		tokens, _ := listTokens(t, node)
		requireOwner(t, "the listed token "+when, tokens[0].Owner, emergencyAdmin)
	}
	check("at first")
	node.Restart()
	check("after a restart")
}

func TestOnlyTheOwnerChangesOrDeletesUntilATakeover(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	owner, other := writer(t, node, "opentofu"), writer(t, node, "external-dns")
	ctx := t.Context()
	settings, www := client.ZoneSettings{Name: "home.example"}, recordSet("www.home.example", "A", 60, "192.0.2.1")
	token := client.APITokenSettings{Name: "dashboard", Role: "read-only", ExpiresAt: inAnHour()}

	createdZone, err := owner.CreateZoneWithResponse(ctx, settings)
	if err != nil || createdZone.JSON201 == nil {
		t.Fatalf("creating the zone: %v", err)
	}
	zone := createdZone.JSON201.Id
	createdSet, err := owner.CreateRecordSetWithResponse(ctx, zone, www)
	if err != nil || createdSet.JSON201 == nil {
		t.Fatalf("creating the record set: %v", err)
	}
	set := createdSet.JSON201.Id
	createdToken, err := owner.CreateApiTokenWithResponse(ctx, token)
	if err != nil || createdToken.JSON201 == nil {
		t.Fatalf("creating the token: %v", err)
	}
	dashboard := createdToken.JSON201.Id
	before := serial(t, node, zone)

	changed := www
	changed.Ttl = 90
	refused := func(what, owner string) func(answer, error) {
		return requireStatus(t, what, http.StatusConflict, `the API token "`+owner+`"`)
	}
	refused("replacing the zone", "opentofu")(other.ReplaceZoneWithResponse(ctx, zone, settings))
	refused("creating the zone again", "opentofu")(other.CreateZoneWithResponse(ctx, settings))
	refused("deleting the zone", "opentofu")(other.DeleteZoneWithResponse(ctx, zone, nil))
	force := true
	refused("forcing the deletion of the zone", "opentofu")(other.DeleteZoneWithResponse(ctx, zone, &client.DeleteZoneParams{Force: &force}))
	refused("replacing the record set", "opentofu")(other.ReplaceRecordSetWithResponse(ctx, zone, set, changed))
	refused("creating the record set again", "opentofu")(other.CreateRecordSetWithResponse(ctx, zone, www))
	refused("creating another record set of that name", "opentofu")(other.CreateRecordSetWithResponse(ctx, zone, changed))
	refused("deleting the record set", "opentofu")(other.DeleteRecordSetWithResponse(ctx, zone, set))
	refused("replacing the token", "opentofu")(other.ReplaceApiTokenWithResponse(ctx, dashboard, token))
	refused("creating the token again", "opentofu")(other.CreateApiTokenWithResponse(ctx, token))
	refused("revoking the token", "opentofu")(other.DeleteApiTokenWithResponse(ctx, dashboard))
	if after := serial(t, node, zone); after != before {
		t.Errorf("serial %d after refused changes, want still %d", after, before)
	}

	for range 2 {
		taken, err := other.TakeOverRecordSetWithResponse(ctx, zone, set)
		if err != nil || taken.JSON200 == nil {
			t.Fatalf("taking the record set over: %v, %s", err, taken.Body)
		}
		requireOwner(t, "the record set after a takeover", taken.JSON200.Owner, tokenOwner("external-dns"))
		if taken.JSON200.Id != set || taken.JSON200.Ttl != 60 {
			t.Errorf("a takeover changed the record set: %s", taken.Body)
		}
	}
	if after := serial(t, node, zone); after != before {
		t.Errorf("serial %d after a takeover, want still %d", after, before)
	}
	refused("the former owner's change", "external-dns")(owner.ReplaceRecordSetWithResponse(ctx, zone, set, changed))
	requireStatus(t, "the new owner's change", http.StatusOK, "")(other.ReplaceRecordSetWithResponse(ctx, zone, set, changed))
	refused("changing the zone of a record set taken over", "opentofu")(other.ReplaceZoneWithResponse(ctx, zone, settings))

	requireStatus(t, "taking the token over", http.StatusOK, `"external-dns"`)(other.TakeOverApiTokenWithResponse(ctx, dashboard))
	requireStatus(t, "revoking the token after that", http.StatusNoContent, "")(other.DeleteApiTokenWithResponse(ctx, dashboard))
	requireStatus(t, "taking the zone over", http.StatusOK, `"external-dns"`)(other.TakeOverZoneWithResponse(ctx, zone))
	requireStatus(t, "changing the zone after that", http.StatusOK, "")(other.ReplaceZoneWithResponse(ctx, zone, settings))

	requireStatus(t, "taking no zone over", http.StatusNotFound, "")(other.TakeOverZoneWithResponse(ctx, "none"))
	requireStatus(t, "taking no record set over", http.StatusNotFound, "")(other.TakeOverRecordSetWithResponse(ctx, zone, "none"))
	requireStatus(t, "taking no token over", http.StatusNotFound, "")(other.TakeOverApiTokenWithResponse(ctx, "none"))
}

func TestRefusalsThatATakeoverOrForceSolvesHaveTheirOwnType(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin, other := t.Context(), node.AdminClient(), writer(t, node, "other")
	settings := client.ZoneSettings{Name: "home.example"}
	zone := createZone(t, node, settings).Id
	requireStatus(t, "creating a record set", http.StatusCreated, "")(other.CreateRecordSetWithResponse(ctx, zone, recordSet("a.home.example", "A", 60, "192.0.2.1")))

	const (
		notOwner    = `"type":"urn:cadastre:problem:not-owner"`
		holdsOthers = `"type":"urn:cadastre:problem:zone-holds-others"`
	)
	requireStatus(t, "changing another's zone", http.StatusConflict, notOwner)(other.ReplaceZoneWithResponse(ctx, zone, settings))
	requireStatus(t, "deleting another's zone", http.StatusConflict, notOwner)(other.DeleteZoneWithResponse(ctx, zone, nil))
	requireStatus(t, "deleting a zone with record sets of others", http.StatusConflict, holdsOthers)(admin.DeleteZoneWithResponse(ctx, zone, nil))

	again, err := other.CreateZoneWithResponse(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if again.StatusCode() != http.StatusConflict || strings.Contains(string(again.Body), `"type"`) {
		t.Errorf("creating another's zone again answered %d: %s, want a conflict without a type", again.StatusCode(), again.Body)
	}
}

func TestOnlyTheOwnerChangesSettingsUntilATakeover(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, owner := t.Context(), writer(t, node, "opentofu")
	otherToken := createToken(t, node, "script", "admin", inAnHour())
	other := node.Client(harness.WithToken(otherToken.Value))
	quad9 := client.UpstreamSettings{Name: "quad9", Address: "192.0.2.53"}
	created, err := owner.CreateUpstreamWithResponse(ctx, quad9)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the upstream: %v", err)
	}
	upstream := created.JSON201.Id
	refused := func(what string) func(answer, error) {
		return requireStatus(t, what, http.StatusConflict, `the API token "opentofu"`)
	}
	refused("creating the upstream again")(other.CreateUpstreamWithResponse(ctx, quad9))
	refused("replacing the upstream")(other.ReplaceUpstreamWithResponse(ctx, upstream, quad9))
	refused("deleting the upstream")(other.DeleteUpstreamWithResponse(ctx, upstream))

	access := client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8"}}
	readAccess := func() *client.Owner {
		t.Helper()
		got, err := node.AdminClient().GetClientAccessWithResponse(ctx)
		if err != nil || got.JSON200 == nil {
			t.Fatalf("reading client access: %v", err)
		}
		return got.JSON200.Owner
	}
	requireOwner(t, "the default client access", readAccess(), nil)
	requireStatus(t, "taking the defaults over", http.StatusNotFound, "defaults")(owner.TakeOverClientAccessWithResponse(ctx))
	requireStatus(t, "replacing the defaults", http.StatusOK, "")(owner.ReplaceClientAccessWithResponse(ctx, access))
	requireOwner(t, "client access", readAccess(), tokenOwner("opentofu"))
	refused("creating client access")(other.CreateClientAccessWithResponse(ctx, access))
	refused("replacing client access")(other.ReplaceClientAccessWithResponse(ctx, access))
	refused("resetting client access")(other.ResetClientAccessWithResponse(ctx))

	limits := client.AuditRetentionSettings{MaxAgeDays: 30, MaxSizeMib: 8}
	requireOwner(t, "the default audit retention", auditRetention(t, node).Owner, nil)
	requireStatus(t, "taking the default limits over", http.StatusNotFound, "defaults")(owner.TakeOverAuditRetentionWithResponse(ctx))
	requireStatus(t, "replacing the default limits", http.StatusOK, "")(owner.ReplaceAuditRetentionWithResponse(ctx, limits))
	requireOwner(t, "audit retention", auditRetention(t, node).Owner, tokenOwner("opentofu"))
	lower := client.AuditRetentionSettings{MaxAgeDays: 1, MaxSizeMib: 1}
	refused("creating audit retention")(other.CreateAuditRetentionWithResponse(ctx, lower))
	refused("replacing audit retention")(other.ReplaceAuditRetentionWithResponse(ctx, lower))
	refused("resetting audit retention")(other.ResetAuditRetentionWithResponse(ctx))
	if got := auditRetention(t, node); got.MaxAgeDays != 30 || got.MaxSizeMib != 8 {
		t.Errorf("after refused changes audit retention is %s", describe(got))
	}

	requireStatus(t, "taking the upstream over", http.StatusOK, `"script"`)(other.TakeOverUpstreamWithResponse(ctx, upstream))
	requireStatus(t, "taking client access over", http.StatusOK, `"script"`)(other.TakeOverClientAccessWithResponse(ctx))
	requireStatus(t, "taking audit retention over", http.StatusOK, `"script"`)(other.TakeOverAuditRetentionWithResponse(ctx))
	requireStatus(t, "renaming the token", http.StatusOK, "")(node.AdminClient().ReplaceApiTokenWithResponse(ctx, otherToken.Id,
		client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: inAnHour()}))
	requireOwner(t, "the upstream after a rename", listUpstreams(t, node)[0].Owner, tokenOwner("renamed"))
	requireOwner(t, "client access after a rename", readAccess(), tokenOwner("renamed"))
	requireOwner(t, "audit retention after a rename", auditRetention(t, node).Owner, tokenOwner("renamed"))

	requireStatus(t, "replacing the upstream after that", http.StatusOK, `"renamed"`)(other.ReplaceUpstreamWithResponse(ctx, upstream, quad9))
	requireStatus(t, "deleting the upstream after that", http.StatusNoContent, "")(other.DeleteUpstreamWithResponse(ctx, upstream))
	requireStatus(t, "resetting client access after that", http.StatusNoContent, "")(other.ResetClientAccessWithResponse(ctx))
	requireOwner(t, "client access after a reset", readAccess(), nil)
	requireStatus(t, "replacing audit retention after that", http.StatusOK, `"renamed"`)(other.ReplaceAuditRetentionWithResponse(ctx, lower))
	requireStatus(t, "resetting audit retention after that", http.StatusNoContent, "")(other.ResetAuditRetentionWithResponse(ctx))
	requireOwner(t, "audit retention after a reset", auditRetention(t, node).Owner, nil)
	requireStatus(t, "taking no upstream over", http.StatusNotFound, "")(other.TakeOverUpstreamWithResponse(ctx, "none"))
}

func TestNewTokenOfTheSameNameOwnsWhatTheOldOneMade(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, www := t.Context(), recordSet("www.home.example", "A", 60, "192.0.2.1")
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	old := createToken(t, node, "opentofu", "admin", inAnHour())
	created, err := node.Client(harness.WithToken(old.Value)).CreateRecordSetWithResponse(ctx, zone, www)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the record set: %v", err)
	}
	set := created.JSON201.Id
	requireStatus(t, "revoking the old token", http.StatusNoContent, "")(node.AdminClient().DeleteApiTokenWithResponse(ctx, old.Id))

	renewed := createToken(t, node, "opentofu", "admin", inAnHour())
	api := node.Client(harness.WithToken(renewed.Value))
	requireStatus(t, "the new token's change", http.StatusOK, "")(api.ReplaceRecordSetWithResponse(ctx, zone, set, www))
	own, err := api.CreateApiTokenWithResponse(ctx, client.APITokenSettings{Name: "child", Role: "admin", ExpiresAt: inAnHour()})
	if err != nil || own.JSON201 == nil {
		t.Fatalf("creating a token: %v", err)
	}

	renamed := client.APITokenSettings{Name: "tofu", Role: "admin", ExpiresAt: inAnHour()}
	requireStatus(t, "the token's takeover of itself", http.StatusOK, "")(api.TakeOverApiTokenWithResponse(ctx, renewed.Id))
	answer, err := api.ReplaceApiTokenWithResponse(ctx, renewed.Id, renamed)
	if err != nil || answer.JSON200 == nil {
		t.Fatalf("renaming the token: %v", err)
	}
	requireOwner(t, "the token that owns itself, in the answer to its new name,", answer.JSON200.Owner, tokenOwner("tofu"))
	check := func(when string) {
		t.Helper()
		requireOwner(t, "the record set "+when, listRecordSets(t, node, zone)[0].Owner, tokenOwner("tofu"))
		tokens, _ := listTokens(t, node)
		requireOwner(t, "the token's token "+when, tokens[0].Owner, tokenOwner("tofu"))
		requireOwner(t, "the zone "+when, listZones(t, node)[0].Owner, emergencyAdmin)
	}
	check("after a rename")
	requireStatus(t, "the renamed token's change", http.StatusOK, "")(api.ReplaceRecordSetWithResponse(ctx, zone, set, www))
	node.Restart()
	check("after a rename and a restart")
}

func TestZoneWithRecordSetsOfOthersIsDeletedOnlyByForce(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	createRecordSet(t, node, zone, recordSet("mine.home.example", "A", 60, "192.0.2.1"))
	for name, host := range map[string]string{"external-dns": "a", "dhcp": "b"} {
		requireStatus(t, "creating a record set", http.StatusCreated, "")(
			writer(t, node, name).CreateRecordSetWithResponse(ctx, zone, recordSet(host+".home.example", "A", 60, "192.0.2.1")))
	}

	requireStatus(t, "deleting the zone", http.StatusConflict, `2 record sets of others: the API token "dhcp", the API token "external-dns"`)(admin.DeleteZoneWithResponse(ctx, zone, nil))
	force := false
	requireStatus(t, "deleting the zone without force", http.StatusConflict, "force=true")(admin.DeleteZoneWithResponse(ctx, zone, &client.DeleteZoneParams{Force: &force}))
	if sets := listRecordSets(t, node, zone); len(sets) != 3 {
		t.Errorf("after a refused deletion the record sets are %+v", sets)
	}
	force = true
	requireStatus(t, "forcing the deletion", http.StatusNoContent, "")(admin.DeleteZoneWithResponse(ctx, zone, &client.DeleteZoneParams{Force: &force}))
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after forcing the deletion the zones are %+v", zones)
	}
}

func personOwner(issuer, subject string) *client.Owner {
	return &client.Owner{Kind: "person", Name: issuer + "#" + subject}
}

func TestPersonOwnsByIssuerAndSubjectOnly(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	ctx := t.Context()
	login := func(at *harness.IdentityProvider, subject, name, email string) *client.ClientWithResponses {
		t.Helper()
		session := mustStartSession(t, node, at.Token(claims{
			"sub": subject, "name": name, "preferred_username": name, "email": email, "groups": []string{"dns_admins"},
		}))
		return node.Client(harness.WithToken(session.Value))
	}
	settings := client.ZoneSettings{Name: "home.example"}
	created, err := login(provider, "id-1", "Joe", "joe@home.example").CreateZoneWithResponse(ctx, settings)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the zone: %v", err)
	}
	zone, first := created.JSON201.Id, personOwner(provider.URL, "id-1")
	requireOwner(t, "the zone", created.JSON201.Owner, first)
	node.Restart()
	requireOwner(t, "the zone after a restart", listZones(t, node)[0].Owner, first)

	requireStatus(t, "a change by the same person with another name and address", http.StatusOK, "")(
		login(provider, "id-1", "Joseph", "joseph@home.example").ReplaceZoneWithResponse(ctx, zone, settings))
	refused := `the person "` + first.Name + `"`
	second := login(provider, "id-2", "Joe", "joe@home.example")
	requireStatus(t, "a change by someone else with the same name and address", http.StatusConflict, refused)(second.ReplaceZoneWithResponse(ctx, zone, settings))

	elsewhere := harness.NewIdentityProvider(t)
	replaceIdentityProvider(t, node, mapping(elsewhere))
	namesake := login(elsewhere, "id-1", "Joe", "joe@home.example")
	requireStatus(t, "a change by the same subject at another issuer", http.StatusConflict, refused)(namesake.ReplaceZoneWithResponse(ctx, zone, settings))
	taken, err := namesake.TakeOverZoneWithResponse(ctx, zone)
	if err != nil || taken.JSON200 == nil {
		t.Fatalf("taking the zone over: %v", err)
	}
	requireOwner(t, "the zone after a takeover", taken.JSON200.Owner, personOwner(elsewhere.URL, "id-1"))
}

func TestOnlyTheOwnerChangesTheIdentityProviderUntilATakeover(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	ctx, admin := t.Context(), node.AdminClient()
	otherToken := createToken(t, node, "script", "admin", inAnHour())
	other := node.Client(harness.WithToken(otherToken.Value))
	session := mustStartSession(t, node, provider.Token(claims{"sub": "id-1", "groups": []string{"dns_admins"}}))
	person := node.Client(harness.WithToken(session.Value))
	settings := mapping(provider)
	ended := settings
	ended.ClientId = "another"

	const notOwner = `"type":"urn:cadastre:problem:not-owner"`
	for _, reason := range []string{"the emergency admin", notOwner} {
		requireStatus(t, "replacing it", http.StatusConflict, reason)(other.ReplaceIdentityProviderWithResponse(ctx, ended))
		requireStatus(t, "removing it", http.StatusConflict, reason)(other.DeleteIdentityProviderWithResponse(ctx))
	}
	again, err := other.CreateIdentityProviderWithResponse(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(again.Body); again.StatusCode() != http.StatusConflict || !strings.Contains(body, "the emergency admin") || strings.Contains(body, `"type"`) {
		t.Errorf("setting it again answered %d: %s, want a conflict without a type", again.StatusCode(), body)
	}

	taken, err := other.TakeOverIdentityProviderWithResponse(ctx)
	if err != nil || taken.JSON200 == nil {
		t.Fatalf("taking it over: %v", err)
	}
	want := client.IdentityProvider{
		Id: "identity-provider", Issuer: settings.Issuer, ClientId: settings.ClientId,
		AdminGroups: settings.AdminGroups, ReadOnlyGroups: settings.ReadOnlyGroups, Owner: tokenOwner("script"),
	}
	if describe(*taken.JSON200) != describe(want) {
		t.Errorf("after a takeover it is %s, want %s", describe(*taken.JSON200), describe(want))
	}
	if code := statusCodeWith(t, node, session.Value); code != http.StatusOK {
		t.Errorf("after refused changes and a takeover a session gets %d", code)
	}
	requireStatus(t, "the former owner's change", http.StatusConflict, `the API token "script"`)(admin.ReplaceIdentityProviderWithResponse(ctx, settings))
	requireStatus(t, "renaming the token", http.StatusOK, "")(admin.ReplaceApiTokenWithResponse(ctx, otherToken.Id,
		client.APITokenSettings{Name: "renamed", Role: "admin", ExpiresAt: inAnHour()}))
	requireOwner(t, "it after a rename", readIdentityProvider(t, node).Owner, tokenOwner("renamed"))
	requireStatus(t, "the new owner's change", http.StatusOK, `"renamed"`)(other.ReplaceIdentityProviderWithResponse(ctx, settings))

	requireStatus(t, "a person's takeover", http.StatusOK, provider.URL+"#id-1")(person.TakeOverIdentityProviderWithResponse(ctx))
	requireStatus(t, "removing it after that", http.StatusNoContent, "")(person.DeleteIdentityProviderWithResponse(ctx))
	requireStatus(t, "taking none over", http.StatusNotFound, "no identity provider")(other.TakeOverIdentityProviderWithResponse(ctx))
}
