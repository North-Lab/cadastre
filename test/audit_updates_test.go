package test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
)

func TestUpdateHasAnEntryForEachRecordSetItChanges(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	const www, api, old = "www.home.example", "api.home.example", "old.home.example"
	key.update(t, node, "creating", updateOf("home.example", addA(www, 1), addA(www, 2), addA(old, 3), addTXT(old, "x")), codeSuccess)
	key.update(t, node, "nothing new", updateOf("home.example", addA(www, 1), deleteName("none.home.example")), codeSuccess)
	key.update(t, node, "changing", updateOf("home.example",
		deleteA(www, 1), addA(www, 4), deleteName(old), addA(api, 5), addTXT(api, "gone"), deleteSet(api, dnsmessage.TypeTXT)), codeSuccess)
	key.update(t, node, "a failed prerequisite", updateOf("home.example", deleteName(www)).after(nameIsAbsent(www)), codeYXDomain)

	ids := map[string]string{}
	for _, entry := range auditHistory(t, node, client.ListAuditHistoryParams{WriterKind: new("update-key")}).Entries {
		if entry.Route != "dns-update" || entry.Action != "update-record-sets" || entry.Writer != *keyOwner("external-dns") ||
			deref(entry.Client) != "127.0.0.1" || entry.Object.Kind != "record-set" || deref(entry.Object.ZoneId) != zone.Id || entry.Refused != nil {
			t.Errorf("the entry is %s", describe(entry))
		}
		ids[deref(entry.Object.Name)+" "+deref(entry.Object.Type)] = deref(entry.Object.Id)
	}
	set := func(name, recordType string, values ...any) fields {
		return fields{"id": ids[name+". "+recordType], "zone_id": zone.Id, "name": name + ".", "type": recordType, "ttl": 300., "values": values, "owner": ownedBy("update-key", "external-dns"), "reverse_records": false}
	}
	entry := func(before, after any) summary { return summary{"external-dns", "update-record-sets", before, after} }
	check := func(when string) {
		t.Helper()
		requireEntries(t, www+when, entriesOf(t, node, www),
			entry(nil, set(www, "A", "192.0.2.1", "192.0.2.2")),
			entry(set(www, "A", "192.0.2.1", "192.0.2.2"), set(www, "A", "192.0.2.2", "192.0.2.4")))
		requireEntries(t, old+when, entriesOf(t, node, old),
			entry(nil, set(old, "A", "192.0.2.3")), entry(nil, set(old, "TXT", `"x"`)),
			entry(set(old, "A", "192.0.2.3"), nil), entry(set(old, "TXT", `"x"`), nil))
		requireEntries(t, api+when, entriesOf(t, node, api), entry(nil, set(api, "A", "192.0.2.5")))
	}
	check(" at first")
	node.Restart()
	check(" after a restart")
}

func TestUpdateRefusedForAnotherOwnerHasAnEntry(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	manual := createRecordSet(t, node, zone.Id, recordSet("manual.home.example", "A", 60, "192.0.2.1"))
	createUpdateKey(t, node, client.NewUpdateKey{Name: "narrow", Zones: []string{"home.example"}, Names: &[]string{"a.home.example"}})
	narrow := signerOf("narrow", "hmac-sha256", testSecret(1))

	for range 2 {
		key.update(t, node, "adding to another's", updateOf("home.example", addA("x.home.example", 1), addA("manual.home.example", 2)), codeRefused)
	}
	narrow.update(t, node, "outside the limits", updateOf("home.example", deleteName("manual.home.example")), codeRefused)

	entries := auditHistory(t, node, client.ListAuditHistoryParams{WriterKind: new("update-key")}).Entries
	if len(entries) != 1 {
		t.Fatalf("the entries are %s, want one refusal", describe(entries))
	}
	got := entries[0]
	if got.Writer != *keyOwner("external-dns") || got.Route != "dns-update" || got.Action != "update-record-sets" ||
		deref(got.Object.Id) != manual.Id || deref(got.Object.Name) != "manual.home.example" || deref(got.Object.Type) != "A" ||
		!strings.Contains(deref(got.Refused), "belongs to the emergency admin") || got.Before != nil || got.After != nil {
		t.Errorf("the entry is %s", describe(got))
	}
}

func TestUpdateKeyHasEntriesWithoutItsSecret(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithKey(t)
	ctx, admin := t.Context(), node.AdminClient()
	key.update(t, node, "creating", updateOf("home.example", addA("www.home.example", 1)), codeSuccess)
	createRecordSet(t, node, zone.Id, recordSet("other.home.example", "A", 60, "192.0.2.1"))
	keys, _ := listUpdateKeys(t, node)
	id := keys[0].Id
	settings := client.ChangedUpdateKey{Name: "external-dns", Zones: []string{"home.example"}, Secret: new(testSecret(2))}
	replace := func(what string) {
		t.Helper()
		requireStatus(t, what, http.StatusOK, "")(admin.ReplaceUpdateKeyWithResponse(ctx, id, settings))
	}
	replace("a new secret")
	replace("the same secret")
	settings.Secret, settings.Name = nil, "External-DNS."
	replace("another spelling")
	settings.Name = "dns"
	replace("a new name")
	settings.ZoneTransfers = new(true)
	replace("the permission for zone transfers")
	requireStatus(t, "deleting the key", http.StatusNoContent, "")(admin.DeleteUpdateKeyWithResponse(ctx, id))

	shown := func(name string, version float64) fields {
		return fields{"id": id, "name": name, "algorithm": "hmac-sha256", "zones": []any{"home.example"}, "zone_transfers": false, "secret_version": version, "owner": ownedBy("emergency-admin", "admin")}
	}
	permitted := shown("dns", 2)
	permitted["zone_transfers"] = true
	entries := entriesOf(t, node, id)
	requireEntries(t, "the key", entries,
		summary{"admin", "create-update-key", nil, shown("external-dns", 1)},
		summary{"admin", "replace-update-key", shown("external-dns", 1), shown("external-dns", 2)},
		summary{"admin", "replace-update-key", shown("external-dns", 2), shown("External-DNS.", 2)},
		summary{"admin", "replace-update-key", shown("External-DNS.", 2), shown("dns", 2)},
		summary{"admin", "replace-update-key", shown("dns", 2), permitted},
		summary{"admin", "delete-update-key", permitted, nil})
	for i, want := range []bool{true, true, false, false, false, false} {
		if got := entries[i].SecretChanged != nil && *entries[i].SecretChanged; got != want {
			t.Errorf("the key's entry %d says that its secret changed: %v, want %v", i, got, want)
		}
	}

	made := entriesOf(t, node, "www.home.example")
	if len(made) != 2 || made[1].Action != "replace-update-key" || made[1].Writer != *emergencyAdmin || made[1].Before == nil || made[1].After == nil ||
		!reflect.DeepEqual((*made[1].Before)["owner"], ownedBy("update-key", "external-dns")) || !reflect.DeepEqual((*made[1].After)["owner"], ownedBy("update-key", "dns")) {
		t.Errorf("the entries of what the key owns are %s, want its creation and its new owner", describe(made))
	}
	if other := entriesOf(t, node, "other.home.example"); len(other) != 1 {
		t.Errorf("an object of another owner has the entries %s", describe(other))
	}
	history := describe(auditHistory(t, node, client.ListAuditHistoryParams{}))
	for _, secret := range []string{testSecret(1), testSecret(2), "sealed"} {
		if strings.Contains(history, secret) {
			t.Errorf("the history has %q", secret)
		}
	}
}
