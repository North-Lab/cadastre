package test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func auditHistory(t *testing.T, node *harness.Node, filter client.ListAuditHistoryParams) client.AuditHistory {
	t.Helper()
	response, err := node.AdminClient().ListAuditHistoryWithResponse(t.Context(), &filter)
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("reading the audit history answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON200
}

// entriesOf returns the entries about one object, oldest first.
func entriesOf(t *testing.T, node *harness.Node, object string) []client.AuditEntry {
	t.Helper()
	entries := auditHistory(t, node, client.ListAuditHistoryParams{Object: &object}).Entries
	slices.Reverse(entries)
	return entries
}

// summary is an entry without what differs from run to run.
type summary struct {
	Writer, Action string
	Before, After  any
}

func requireEntries(t *testing.T, what string, got []client.AuditEntry, want ...summary) {
	t.Helper()
	var summaries []summary
	for _, entry := range got {
		s := summary{Writer: entry.Writer.Name, Action: entry.Action}
		if entry.Before != nil {
			s.Before = *entry.Before
		}
		if entry.After != nil {
			s.After = *entry.After
		}
		if entry.Refused != nil {
			t.Errorf("an entry of %s is refused: %s", what, describe(entry))
		}
		summaries = append(summaries, s)
	}
	if !reflect.DeepEqual(summaries, want) {
		t.Errorf("the entries of %s are\n%s, want\n%s", what, describe(summaries), describe(want))
	}
}

type fields = map[string]any

func ownedBy(kind, name string) fields { return fields{"kind": kind, "name": name} }

func TestEveryChangeOfARecordSetHasAnEntry(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, tofu, admin := t.Context(), writer(t, node, "opentofu"), node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	www := recordSet("www.home.example", "A", 60, "192.0.2.1")
	start := time.Now()
	created, err := tofu.CreateRecordSetWithResponse(ctx, zone, www)
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the record set: %v", err)
	}
	id := created.JSON201.Id
	requireStatus(t, "repeating the creation", http.StatusOK, "")(tofu.CreateRecordSetWithResponse(ctx, zone, www))
	requireStatus(t, "changing nothing", http.StatusOK, "")(tofu.ReplaceRecordSetWithResponse(ctx, zone, id, www))
	requireStatus(t, "taking it over", http.StatusOK, "")(admin.TakeOverRecordSetWithResponse(ctx, zone, id))
	requireStatus(t, "taking it over again", http.StatusOK, "")(admin.TakeOverRecordSetWithResponse(ctx, zone, id))
	www.Ttl, www.Values = 90, []string{"192.0.2.2"}
	requireStatus(t, "changing it", http.StatusOK, "")(admin.ReplaceRecordSetWithResponse(ctx, zone, id, www))
	requireStatus(t, "deleting it", http.StatusNoContent, "")(admin.DeleteRecordSetWithResponse(ctx, zone, id))
	end := time.Now()

	set := func(ttl float64, value string, owner fields) fields {
		return fields{"id": id, "zone_id": zone, "name": "www.home.example", "type": "A", "ttl": ttl, "values": []any{value}, "reverse_records": false, "owner": owner}
	}
	tofuOwner, adminOwner := ownedBy("api-token", "opentofu"), ownedBy("emergency-admin", "admin")
	want := []summary{
		{"opentofu", "create-record-set", nil, set(60, "192.0.2.1", tofuOwner)},
		{"admin", "take-over-record-set", set(60, "192.0.2.1", tofuOwner), set(60, "192.0.2.1", adminOwner)},
		{"admin", "replace-record-set", set(60, "192.0.2.1", adminOwner), set(90, "192.0.2.2", adminOwner)},
		{"admin", "delete-record-set", set(90, "192.0.2.2", adminOwner), nil},
	}
	check := func(when string) {
		t.Helper()
		for _, spelling := range []string{id, "www.home.example", "WWW.Home.example."} {
			requireEntries(t, spelling+" "+when, entriesOf(t, node, spelling), want...)
		}
	}
	check("at first")
	before := entriesOf(t, node, id)
	for _, entry := range before {
		object := entry.Object
		if entry.Route != "api" || object.Kind != "record-set" || deref(object.Name) != "www.home.example" ||
			deref(object.Type) != "A" || deref(object.ZoneId) != zone {
			t.Errorf("the entry is %s", describe(entry))
		}
		if entry.Time.Before(start) || entry.Time.After(end) {
			t.Errorf("the time is %s, want one from %s to %s", entry.Time, start, end)
		}
		if deref(entry.Client) != "127.0.0.1" {
			t.Errorf("the client is %s", describe(entry.Client))
		}
	}
	node.Restart()
	check("after a restart")
	if after := entriesOf(t, node, id); !reflect.DeepEqual(after, before) {
		t.Errorf("after a restart the entries are %s, want %s", describe(after), describe(before))
	}
	if strings.Contains(describe(auditHistory(t, node, client.ListAuditHistoryParams{})), "serial") {
		t.Error("an entry has a serial number, which changes without an entry of its own")
	}
}

func deref[T any](value *T) T {
	if value == nil {
		return *new(T)
	}
	return *value
}

func TestEveryKindOfObjectHasEntriesWithoutSecrets(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	owner := ownedBy("emergency-admin", "admin")

	settings := client.ZoneSettings{Name: "home.example"}
	zone := createZone(t, node, settings)
	refresh := int32(1)
	overlay := true
	settings.Soa, settings.Overlay = &client.SOA{Refresh: &refresh}, &overlay
	requireStatus(t, "changing the zone", http.StatusOK, "")(admin.ReplaceZoneWithResponse(ctx, zone.Id, settings))
	soa := func(refresh float64) fields {
		return fields{"primary_server": "home.example", "mailbox": "nobody.invalid.", "refresh": refresh, "retry": 1200., "expire": 604800., "negative_ttl": 300., "ttl": 3600.}
	}
	first := fields{"id": zone.Id, "name": "home.example", "overlay": false, "soa": soa(3600), "owner": owner}
	second := fields{"id": zone.Id, "name": "home.example", "overlay": true, "soa": soa(1), "owner": owner}
	requireEntries(t, "the zone", entriesOf(t, node, "home.example"),
		summary{"admin", "create-zone", nil, first}, summary{"admin", "replace-zone", first, second})

	upstream := createUpstream(t, node, "quad9", "192.0.2.53")
	requireStatus(t, "deleting the upstream", http.StatusNoContent, "")(admin.DeleteUpstreamWithResponse(ctx, upstream.Id))
	quad9 := fields{"id": upstream.Id, "name": "quad9", "address": "192.0.2.53", "protocol": "plain", "mix_with_encrypted": false, "only_for_rules": false, "owner": owner}
	requireEntries(t, "the upstream", entriesOf(t, node, "quad9"),
		summary{"admin", "create-upstream", nil, quad9}, summary{"admin", "delete-upstream", quad9, nil})

	var defaults []any
	for _, text := range allowedRanges(t, node) {
		defaults = append(defaults, text)
	}
	requireStatus(t, "resetting the defaults", http.StatusNoContent, "")(admin.ResetClientAccessWithResponse(ctx))
	requireStatus(t, "setting client access", http.StatusOK, "")(admin.ReplaceClientAccessWithResponse(ctx, client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8"}}))
	requireStatus(t, "resetting client access", http.StatusNoContent, "")(admin.ResetClientAccessWithResponse(ctx))
	unset, set := fields{"id": "client-access", "allowed_ranges": defaults}, fields{"id": "client-access", "allowed_ranges": []any{"127.0.0.0/8"}, "owner": owner}
	requireEntries(t, "client access", entriesOf(t, node, "client-access"),
		summary{"admin", "replace-client-access", unset, set}, summary{"admin", "reset-client-access", set, unset})

	expiry := inAnHour()
	token := createToken(t, node, "dashboard", "admin", expiry)
	requireStatus(t, "changing the token", http.StatusOK, "")(admin.ReplaceApiTokenWithResponse(ctx, token.Id, client.APITokenSettings{Name: "dashboard", Role: "read-only", ExpiresAt: expiry}))
	requireStatus(t, "revoking the token", http.StatusNoContent, "")(admin.DeleteApiTokenWithResponse(ctx, token.Id))
	dashboard := func(role string) fields {
		return fields{"id": token.Id, "name": "dashboard", "role": role, "expires_at": expiry, "owner": owner}
	}
	entries := entriesOf(t, node, "dashboard")
	requireEntries(t, "the token", entries,
		summary{"admin", "create-token", nil, dashboard("admin")},
		summary{"admin", "replace-token", dashboard("admin"), dashboard("read-only")},
		summary{"admin", "delete-token", dashboard("read-only"), nil})
	for i, want := range []bool{true, false, false} {
		if got := entries[i].SecretChanged != nil && *entries[i].SecretChanged; got != want {
			t.Errorf("the token's entry %d says that its secret changed: %v, want %v", i, got, want)
		}
	}
}

// A field that the API adds to an object, but not to its entries, fails here.
func TestEntriesShowObjectsAsTheAPIDoes(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	name := "dns.quad9.net"
	doh := client.UpstreamSettingsProtocolDoh
	plain := createUpstream(t, node, "plain", "192.0.2.53").Id
	encrypted, err := admin.CreateUpstreamWithResponse(ctx, client.UpstreamSettings{Name: "encrypted", Address: "192.0.2.53", Protocol: &doh, TlsName: &name})
	if err != nil || encrypted.JSON201 == nil {
		t.Fatalf("creating an encrypted upstream: %v", err)
	}
	rule := createRule(t, node, "TS.net", client.Upstream{Id: plain}).Id
	requireStatus(t, "setting stale answers", http.StatusCreated, "")(admin.CreateStaleAnswersWithResponse(ctx, client.StaleAnswersSettings{MaxAge: 60}))
	requireStatus(t, "setting the query log", http.StatusCreated, "")(admin.CreateQueryLogWithResponse(ctx, client.QueryLogSettings{}))
	requireStatus(t, "setting the snapshot schedule", http.StatusCreated, "")(admin.CreateSnapshotScheduleWithResponse(ctx, client.SnapshotScheduleSettings{Keep: 1}))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	set := createRecordSet(t, node, zone, recordSet("www.home.example", "A", 60, "192.0.2.1")).Id
	token := createToken(t, node, "tool", "read-only", inAnHour()).Id
	requireStatus(t, "setting client access", http.StatusCreated, "")(admin.CreateClientAccessWithResponse(ctx, client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8"}}))
	requireStatus(t, "setting audit retention", http.StatusCreated, "")(admin.CreateAuditRetentionWithResponse(ctx, client.AuditRetentionSettings{MaxAgeDays: 30, MaxSizeMib: 8}))

	network, err := admin.CreateNetworkWithResponse(ctx, client.NetworkSettings{Name: "lan", AddressRange: "192.0.2.0/24"})
	if err != nil || network.JSON201 == nil {
		t.Fatalf("creating a network: %v", err)
	}
	list := createBlocklist(t, node, "ads", "http://127.0.0.1:1/ads").Id
	policy, err := admin.CreateFilteringPolicyWithResponse(ctx, client.FilteringPolicySettings{Name: "family", Block: &[]string{"ads.example"}, BlocklistIds: &[]string{list}})
	if err != nil || policy.JSON201 == nil {
		t.Fatalf("creating a filtering policy: %v", err)
	}
	group, err := admin.CreateClientGroupWithResponse(ctx, client.ClientGroupSettings{Name: "tv", NetworkIds: &[]string{network.JSON201.Id}, FilteringPolicyId: &policy.JSON201.Id})
	if err != nil || group.JSON201 == nil {
		t.Fatalf("creating a client group: %v", err)
	}
	requireStatus(t, "setting the default policy", http.StatusCreated, "")(admin.CreateDefaultFilteringPolicyWithResponse(ctx, client.DefaultFilteringPolicySettings{FilteringPolicyId: policy.JSON201.Id}))
	limited, _ := createUpdateKey(t, node, client.NewUpdateKey{Name: "Limited", Zones: []string{"home.example"}, Names: &[]string{"*.home.example"}, Types: &[]string{"A"}})
	unlimited, _ := createUpdateKey(t, node, client.NewUpdateKey{Name: "unlimited", Zones: []string{"home.example"}})
	provider := client.IdentityProviderSettings{Issuer: "https://id.example.com", ClientId: "cadastre", AdminGroups: &[]string{"dns_admins"}}
	requireStatus(t, "setting the identity provider", http.StatusCreated, "")(admin.CreateIdentityProviderWithResponse(ctx, provider))

	virtualIP, err := admin.CreateVirtualIpWithResponse(ctx, client.VirtualIPSettings{Name: "lan", Address: "192.0.2.54", VirtualRouterId: 53})
	if err != nil || virtualIP.JSON201 == nil {
		t.Fatalf("creating a virtual IP: %v", err)
	}
	listed, err := admin.CreateVirtualIpWithResponse(ctx, client.VirtualIPSettings{
		Name: "listed", Address: "192.0.2.55", VirtualRouterId: 54, TakeBackAfter: new(int64(60)),
		NodeAddresses: &[]string{"192.0.2.1", "192.0.2.2"}, PreferredNodes: &[]string{"node-2", "node-1"},
	})
	if err != nil || listed.JSON201 == nil {
		t.Fatalf("creating a virtual IP with lists: %v", err)
	}

	require := func(object string) func(answer, error) {
		return func(got answer, err error) {
			t.Helper()
			var shown fields
			if err != nil || json.Unmarshal(got.GetBody(), &shown) != nil || shown["id"] != object {
				t.Fatalf("reading %s: %v, %s", object, err, got.GetBody())
			}
			delete(shown, "$schema")
			delete(shown, "serial")
			entries := entriesOf(t, node, object)
			if len(entries) != 1 || entries[0].After == nil || !reflect.DeepEqual(*entries[0].After, shown) {
				t.Errorf("the entries of %s are %s, want one with %s", object, describe(entries), describe(shown))
			}
		}
	}
	require(plain)(admin.GetUpstreamWithResponse(ctx, plain))
	require(encrypted.JSON201.Id)(admin.GetUpstreamWithResponse(ctx, encrypted.JSON201.Id))
	require(rule)(admin.GetForwardingRuleWithResponse(ctx, rule))
	require("stale-answers")(admin.GetStaleAnswersWithResponse(ctx))
	require("query-log")(admin.GetQueryLogWithResponse(ctx))
	require("snapshot-schedule")(admin.GetSnapshotScheduleWithResponse(ctx))
	require(set)(admin.GetRecordSetWithResponse(ctx, zone, set))
	require(zone)(admin.GetZoneWithResponse(ctx, zone))
	require(token)(admin.GetApiTokenWithResponse(ctx, token))
	require(limited.Id)(admin.GetUpdateKeyWithResponse(ctx, limited.Id))
	require(unlimited.Id)(admin.GetUpdateKeyWithResponse(ctx, unlimited.Id))
	require("client-access")(admin.GetClientAccessWithResponse(ctx))
	require("audit-retention")(admin.GetAuditRetentionWithResponse(ctx))
	require(network.JSON201.Id)(admin.GetNetworkWithResponse(ctx, network.JSON201.Id))
	require(list)(admin.GetBlocklistWithResponse(ctx, list))
	require(policy.JSON201.Id)(admin.GetFilteringPolicyWithResponse(ctx, policy.JSON201.Id))
	require(group.JSON201.Id)(admin.GetClientGroupWithResponse(ctx, group.JSON201.Id))
	require("default-filtering-policy")(admin.GetDefaultFilteringPolicyWithResponse(ctx))
	require("identity-provider")(admin.GetIdentityProviderWithResponse(ctx))
	require(virtualIP.JSON201.Id)(admin.GetVirtualIpWithResponse(ctx, virtualIP.JSON201.Id))
	require(listed.JSON201.Id)(admin.GetVirtualIpWithResponse(ctx, listed.JSON201.Id))
}

func TestLoginAndLogoutOfAPersonHaveEntries(t *testing.T) {
	t.Parallel()
	node, provider := startWithIdentityProvider(t)
	session := mustStartSession(t, node, provider.Token(claims{"sub": "stable-id", "email": "joe@home.example", "groups": []string{"family"}}))
	requireStatus(t, "logging out", http.StatusNoContent, "")(node.Client(harness.WithToken(session.Value)).DeleteSessionWithResponse(t.Context()))

	person := provider.URL + "#stable-id"
	entries := auditHistory(t, node, client.ListAuditHistoryParams{Writer: &person}).Entries
	if len(entries) != 2 || entries[0].Action != "delete-session" || entries[1].Action != "create-session" {
		t.Fatalf("the entries of the person are %s, want a login and a logout", describe(entries))
	}
	for _, entry := range entries {
		if entry.Writer.Kind != "person" || entry.Object.Kind != "session" || deref(entry.Object.Name) != person || deref(entry.Client) != "127.0.0.1" {
			t.Errorf("the entry is %s", describe(entry))
		}
	}
	login := entries[1]
	if login.Before != nil || login.After == nil || (*login.After)["subject"] != "stable-id" || (*login.After)["expires_at"] != session.ExpiresAt.Format(time.RFC3339) ||
		login.SecretChanged == nil || !*login.SecretChanged || !reflect.DeepEqual(entries[0].Before, login.After) || entries[0].After != nil {
		t.Errorf("the entries are %s", describe(entries))
	}
	for _, secret := range []string{session.Value, "hash", "joe@home.example", "family"} {
		if strings.Contains(describe(entries), secret) {
			t.Errorf("the entries have %q: %s", secret, describe(entries))
		}
	}
}

func TestDeletionOfAZoneHasAnEntryForEachRecordSet(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	createRecordSet(t, node, zone, recordSet("mine.home.example", "A", 60, "192.0.2.1"))
	requireStatus(t, "creating a record set", http.StatusCreated, "")(writer(t, node, "dhcp").CreateRecordSetWithResponse(ctx, zone, recordSet("laptop.home.example", "A", 60, "192.0.2.2")))
	requireStatus(t, "deleting the zone", http.StatusConflict, "force=true")(admin.DeleteZoneWithResponse(ctx, zone, nil))
	force := true
	requireStatus(t, "forcing the deletion", http.StatusNoContent, "")(admin.DeleteZoneWithResponse(ctx, zone, &client.DeleteZoneParams{Force: &force}))

	entries := entriesOf(t, node, zone)
	if len(entries) != 3 || entries[1].Action != "delete-zone" || !strings.Contains(deref(entries[1].Refused), "record sets of others") {
		t.Fatalf("the entries of the zone are %s, want a refusal between its creation and its deletion", describe(entries))
	}
	requireDeleted := func(entry client.AuditEntry) {
		t.Helper()
		if entry.Action != "delete-zone" || entry.Writer.Name != "admin" || entry.Before == nil || entry.After != nil || entry.Refused != nil {
			t.Errorf("the entry is %s, want the zone's deletion", describe(entry))
		}
	}
	requireDeleted(entries[2])
	for _, name := range []string{"mine.home.example", "laptop.home.example"} {
		entries := entriesOf(t, node, name)
		if len(entries) != 2 {
			t.Fatalf("the entries of %s are %s", name, describe(entries))
		}
		requireDeleted(entries[1])
	}
}

func TestNewNameOfATokenHasAnEntryForEachObjectItOwns(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx := t.Context()
	token := createToken(t, node, "opentofu", "admin", inAnHour())
	tofu := node.Client(harness.WithToken(token.Value))
	created, err := tofu.CreateZoneWithResponse(ctx, client.ZoneSettings{Name: "home.example"})
	if err != nil || created.JSON201 == nil {
		t.Fatalf("creating the zone: %v", err)
	}
	zone := created.JSON201.Id
	requireStatus(t, "creating a record set", http.StatusCreated, "")(tofu.CreateRecordSetWithResponse(ctx, zone, recordSet("www.home.example", "A", 60, "192.0.2.1")))
	createRecordSet(t, node, zone, recordSet("other.home.example", "A", 60, "192.0.2.1"))
	upstream, err := tofu.CreateUpstreamWithResponse(ctx, client.UpstreamSettings{Name: "quad9", Address: "192.0.2.53"})
	if err != nil || upstream.JSON201 == nil {
		t.Fatalf("creating an upstream: %v", err)
	}
	requireStatus(t, "creating a forwarding rule", http.StatusCreated, "")(tofu.CreateForwardingRuleWithResponse(ctx, ruleFor("ts.net", *upstream.JSON201)))
	requireStatus(t, "setting stale answers", http.StatusOK, "")(tofu.ReplaceStaleAnswersWithResponse(ctx, client.StaleAnswersSettings{MaxAge: 60}))
	requireStatus(t, "setting the query log", http.StatusOK, "")(tofu.ReplaceQueryLogWithResponse(ctx, client.QueryLogSettings{Enabled: true}))
	requireStatus(t, "setting client access", http.StatusOK, "")(tofu.ReplaceClientAccessWithResponse(ctx, client.ClientAccessSettings{AllowedRanges: []string{"127.0.0.0/8"}}))
	requireStatus(t, "setting audit retention", http.StatusOK, "")(tofu.ReplaceAuditRetentionWithResponse(ctx, client.AuditRetentionSettings{MaxAgeDays: 1, MaxSizeMib: 1}))
	requireStatus(t, "setting the identity provider", http.StatusCreated, "")(tofu.CreateIdentityProviderWithResponse(ctx, client.IdentityProviderSettings{Issuer: "https://id.example.com", ClientId: "cadastre", AdminGroups: &[]string{"a"}}))
	requireStatus(t, "creating a network", http.StatusCreated, "")(tofu.CreateNetworkWithResponse(ctx, client.NetworkSettings{Name: "lan", AddressRange: "192.0.2.0/24"}))
	requireStatus(t, "creating a virtual IP", http.StatusCreated, "")(tofu.CreateVirtualIpWithResponse(ctx, client.VirtualIPSettings{Name: "dns", Address: "192.0.2.54", VirtualRouterId: 53}))
	requireStatus(t, "creating a client group", http.StatusCreated, "")(tofu.CreateClientGroupWithResponse(ctx, client.ClientGroupSettings{Name: "tv"}))
	requireStatus(t, "creating a blocklist", http.StatusCreated, "")(tofu.CreateBlocklistWithResponse(ctx, client.BlocklistSettings{Name: "ads", Url: "http://127.0.0.1:1/ads"}))
	policy, err := tofu.CreateFilteringPolicyWithResponse(ctx, client.FilteringPolicySettings{Name: "family"})
	if err != nil || policy.JSON201 == nil {
		t.Fatalf("creating a filtering policy: %v", err)
	}
	requireStatus(t, "setting the default policy", http.StatusCreated, "")(tofu.CreateDefaultFilteringPolicyWithResponse(ctx, client.DefaultFilteringPolicySettings{FilteringPolicyId: policy.JSON201.Id}))
	second, err := tofu.CreateApiTokenWithResponse(ctx, client.APITokenSettings{Name: "second", Role: "read-only", ExpiresAt: inAnHour()})
	if err != nil || second.JSON201 == nil {
		t.Fatalf("creating a second token: %v", err)
	}
	key, err := tofu.CreateUpdateKeyWithResponse(ctx, client.NewUpdateKey{Name: "dhcp", Zones: []string{"home.example"}, Secret: testSecret(1)})
	if err != nil || key.JSON201 == nil {
		t.Fatalf("creating an update key: %v", err)
	}
	requireStatus(t, "the token's takeover of itself", http.StatusOK, "")(tofu.TakeOverApiTokenWithResponse(ctx, token.Id))
	requireStatus(t, "renaming the token", http.StatusOK, "")(tofu.ReplaceApiTokenWithResponse(ctx, token.Id, client.APITokenSettings{Name: "tofu", Role: "admin", ExpiresAt: inAnHour()}))

	for _, object := range []string{zone, "www.home.example", "quad9", "TS.net.", "stale-answers", "query-log", "client-access", "audit-retention", "identity-provider", "lan", "tv", "family", "ads", "dns", "default-filtering-policy", second.JSON201.Id, key.JSON201.Id, token.Id} {
		entries := entriesOf(t, node, object)
		renames := 0
		for _, entry := range entries {
			if entry.Action == "replace-token" {
				renames++
			}
		}
		if renames != 1 {
			t.Errorf("%s has %d entries of the new name, want one", object, renames)
		}
		last := entries[len(entries)-1]
		if last.Action != "replace-token" || last.Before == nil || last.After == nil ||
			!reflect.DeepEqual((*last.Before)["owner"], ownedBy("api-token", "opentofu")) || !reflect.DeepEqual((*last.After)["owner"], ownedBy("api-token", "tofu")) {
			t.Errorf("the last entry of %s is %s, want its new owner", object, describe(last))
		}
	}
	if entries := entriesOf(t, node, "other.home.example"); len(entries) != 1 {
		t.Errorf("an object of another owner has the entries %s", describe(entries))
	}
}

func TestRefusedChangeOfAnothersObjectHasAnEntry(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, other := t.Context(), writer(t, node, "external-dns")
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	www := recordSet("www.home.example", "A", 60, "192.0.2.1")
	set := createRecordSet(t, node, zone, www).Id
	www.Ttl = 90
	requireStatus(t, "changing another's record set", http.StatusConflict, "belongs to")(other.ReplaceRecordSetWithResponse(ctx, zone, set, www))
	requireStatus(t, "changing no record set", http.StatusNotFound, "")(other.ReplaceRecordSetWithResponse(ctx, zone, "none", www))
	requireStatus(t, "creating a record set that another has", http.StatusConflict, "belongs to")(other.CreateRecordSetWithResponse(ctx, zone, www))
	requireStatus(t, "deleting the zone of another", http.StatusConflict, "belongs to")(other.DeleteZoneWithResponse(ctx, zone, nil))

	name := "external-dns"
	refused := auditHistory(t, node, client.ListAuditHistoryParams{Writer: &name}).Entries
	if len(refused) != 2 {
		t.Fatalf("the entries are %s, want the two refusals", describe(refused))
	}
	for i, want := range []struct{ action, id, name string }{{"delete-zone", zone, "home.example"}, {"replace-record-set", set, "www.home.example"}} {
		got := refused[i]
		if got.Action != want.action || deref(got.Object.Id) != want.id || deref(got.Object.Name) != want.name ||
			!strings.Contains(deref(got.Refused), "belongs to the emergency admin") || got.Before != nil || got.After != nil {
			t.Errorf("the entry is %s, want the refused %s", describe(got), want.action)
		}
	}
}

func TestLoginOfTheEmergencyAdminHasAnEntry(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	token := createToken(t, node, "tool", "read-only", inAnHour())
	if code := statusCodeWith(t, node, token.Value); code != http.StatusOK {
		t.Fatalf("the token gets %d", code)
	}
	requireStatus(t, "a wrong password", http.StatusUnauthorized, "")(node.Client(harness.WithPassword(harness.AdminUser, "guess")).GetStatusWithResponse(t.Context()))
	logins := func() (found []client.AuditEntry) {
		t.Helper()
		for _, entry := range auditHistory(t, node, client.ListAuditHistoryParams{}).Entries {
			if entry.Action == "log-in" {
				found = append(found, entry)
			}
		}
		return found
	}
	got := logins()
	if len(got) != 1 {
		t.Fatalf("after several requests from one address the logins are %s, want one", describe(got))
	}
	login := got[0]
	if login.Writer != *emergencyAdmin || login.Object.Kind != "emergency-admin" || deref(login.Client) != "127.0.0.1" || login.Before != nil || login.After != nil {
		t.Errorf("the login is %s", describe(login))
	}
	node.Restart()
	if got := logins(); len(got) != 2 {
		t.Errorf("after a restart the logins are %s, want another one", describe(got))
	}
}

func TestAuditHistoryIsFilteredAndPaged(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, namesake := t.Context(), writer(t, node, "admin")
	for _, name := range []string{"a.example", "b.example", "c.example"} {
		createZone(t, node, client.ZoneSettings{Name: name})
		requireStatus(t, "creating a zone", http.StatusCreated, "")(namesake.CreateZoneWithResponse(ctx, client.ZoneSettings{Name: "token-" + name}))
	}
	names := func(filter client.ListAuditHistoryParams) (found []string) {
		t.Helper()
		for _, entry := range auditHistory(t, node, filter).Entries {
			if entry.Object.Kind == "zone" {
				found = append(found, deref(entry.Object.Name))
			}
		}
		return found
	}
	require := func(what string, filter client.ListAuditHistoryParams, want ...string) {
		t.Helper()
		if got := names(filter); !slices.Equal(got, want) {
			t.Errorf("%s gives %q, want %q", what, got, want)
		}
	}
	all := []string{"token-c.example", "c.example", "token-b.example", "b.example", "token-a.example", "a.example"}
	admin, token, none := "admin", "api-token", "none"
	require("no filter", client.ListAuditHistoryParams{}, all...)
	require("a name of two writers", client.ListAuditHistoryParams{Writer: &admin}, all...)
	require("a name and a kind", client.ListAuditHistoryParams{Writer: &admin, WriterKind: &token}, "token-c.example", "token-b.example", "token-a.example")
	require("another writer", client.ListAuditHistoryParams{Writer: &none})
	require("another object", client.ListAuditHistoryParams{Object: &none})

	object := "b.example."
	at := auditHistory(t, node, client.ListAuditHistoryParams{Object: &object}).Entries[0].Time
	require("since", client.ListAuditHistoryParams{Since: &at}, all[:4]...)
	require("until", client.ListAuditHistoryParams{Until: &at}, all[4:]...)
	require("since, a writer and a kind", client.ListAuditHistoryParams{Since: &at, Writer: &admin, WriterKind: &token}, "token-c.example", "token-b.example")

	limit := int64(2)
	filter := client.ListAuditHistoryParams{WriterKind: &token, Limit: &limit}
	first := auditHistory(t, node, filter)
	if len(first.Entries) != 2 || first.Next == nil {
		t.Fatalf("the first page is %s, want two entries and a next page", describe(first))
	}
	createZone(t, node, client.ZoneSettings{Name: "between.example"})
	filter.Before = first.Next
	second := auditHistory(t, node, filter)
	if len(second.Entries) != 1 || deref(second.Entries[0].Object.Name) != "token-a.example" || second.Next != nil {
		t.Errorf("the second page is %s, want the last entry", describe(second))
	}
}

func TestOldestEntriesMakeRoomForNewOnes(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	ctx, admin := t.Context(), node.AdminClient()
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"}).Id
	requireStatus(t, "lowering the limit", http.StatusOK, `"max_size_mib":1`)(admin.ReplaceAuditRetentionWithResponse(ctx, client.AuditRetentionSettings{MaxAgeDays: 90, MaxSizeMib: 1}))
	const changes, length = 30, 50_000
	text := func(i int) string { return `"` + strings.Repeat(string(rune('a'+i%26)), length) + `"` }
	set := createRecordSet(t, node, zone, recordSet("big.home.example", "TXT", 60, text(0))).Id
	for i := range changes {
		requireStatus(t, "changing the record set", http.StatusOK, "")(admin.ReplaceRecordSetWithResponse(ctx, zone, set, recordSet("big.home.example", "TXT", 60, text(i+1))))
	}
	check := func(when string) []client.AuditEntry {
		t.Helper()
		history := auditHistory(t, node, client.ListAuditHistoryParams{}).Entries
		size := len(describe(history))
		if size > 1<<20 || size < 1<<20-3*length {
			t.Errorf("%s the entries take %d bytes, want nearly 1 MiB", when, size)
		}
		if len(entriesOf(t, node, zone)) != 0 {
			t.Errorf("%s the oldest entry is still there", when)
		}
		return history
	}
	before := check("at first")
	if values := (*before[0].After)["values"]; !reflect.DeepEqual(values, []any{text(changes)}) {
		t.Error("the latest change has no entry")
	}
	node.Restart()
	// The restart brings one more login, which can push out one more entry.
	if after := check("after a restart"); !reflect.DeepEqual(after[1:len(before)-1], before[:len(before)-2]) {
		t.Error("after a restart the entries are others")
	}
}
