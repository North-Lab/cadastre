package test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const homeZone = `
resource "cadastre_zone" "home" {
  name = "home.example"
}
`

const www = `
resource "cadastre_record_set" "www" {
  zone_id = cadastre_zone.home.id
  name    = "www.home.example"
  type    = "A"
  ttl     = 300
  values  = ["192.0.2.10", "192.0.2.11"]
}
`

func startWithTofu(t *testing.T, config string) (*harness.Node, *harness.Tofu) {
	t.Helper()
	node := harness.Start(t, harness.NewConfig(t))
	tofu := harness.NewTofu(t, node)
	tofu.Write(config)
	return node, tofu
}

func requirePlan(t *testing.T, tofu *harness.Tofu, want map[string]string) {
	t.Helper()
	if got := tofu.Plan(); !maps.Equal(got, want) {
		t.Errorf("the plan is %v, want %v", got, want)
	}
}

func TestTofuManagesAZoneAndItsRecordSets(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www+`
resource "cadastre_record_set" "text" {
  zone_id = cadastre_zone.home.id
  name    = "*.Home.example."
  type    = "TXT"
  ttl     = 0
  values  = ["\"v=spf1 -all\" \"a;b\""]
}
`)
	tofu.Apply()
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 300 A 192.0.2.10", "www.home.example. 300 A 192.0.2.11"}) {
		t.Errorf("the answer is %q", got)
	}
	if got := ask(t, node, "udp", question{name: "x.home.example.", recordType: dnsmessage.TypeTXT}).Answers; len(got) != 1 {
		t.Errorf("the wildcard answers %v", got)
	}

	tofu.MustRun("destroy", "-auto-approve")
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("after a destroy there are still %+v", zones)
	}
}

func TestTofuChangesObjectsInPlaceUnlessTheyBecomeOthers(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	tofu.Apply()
	zone := listZones(t, node)[0]
	set := listRecordSets(t, node, zone.Id)[0]

	tofu.Write(homeZone + strings.Replace(www, `"192.0.2.10", "192.0.2.11"`, `"192.0.2.11", "192.0.2.10"`, 1))
	requirePlan(t, tofu, map[string]string{})

	tofu.Write(strings.Replace(homeZone, "home.example", "Home.Example.", 1) +
		strings.NewReplacer("www.home.example", "WWW.home.example.", "300", "60", `, "192.0.2.11"`, "").Replace(www))
	requirePlan(t, tofu, map[string]string{"cadastre_zone.home": "update", "cadastre_record_set.www": "update"})
	tofu.Apply()
	want := client.RecordSet{Id: set.Id, ZoneId: zone.Id, Name: "WWW.home.example.", Type: "A", Ttl: 60, Values: []string{"192.0.2.10"}, ReverseRecords: new(false), Owner: emergencyAdmin}
	if got := listRecordSets(t, node, zone.Id); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("the record set is %+v, want %+v", got, want)
	}

	tofu.Write(homeZone + strings.Replace(www, "www.home", "web.home", 1))
	requirePlan(t, tofu, map[string]string{"cadastre_zone.home": "update", "cadastre_record_set.www": "delete create"})
	tofu.Apply()
	if got := listRecordSets(t, node, zone.Id); len(got) != 1 || got[0].Name != "web.home.example" || got[0].Id == set.Id {
		t.Errorf("after a new name the record sets are %+v", got)
	}

	tofu.Write(strings.ReplaceAll(homeZone+www, "home.example", "lab.example"))
	requirePlan(t, tofu, map[string]string{"cadastre_zone.home": "delete create", "cadastre_record_set.www": "delete create"})
	tofu.Apply()
	if got := listZones(t, node); len(got) != 1 || got[0].Name != "lab.example" {
		t.Errorf("after a new name the zones are %+v", got)
	}
}

func TestTofuGivesSOASettingsTheDefaultsOfTheAPI(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	tofu.Apply()
	defaults := createZone(t, node, client.ZoneSettings{Name: "other.example"}).Soa
	primary := "home.example"
	defaults.PrimaryServer = &primary
	if got := listZones(t, node)[0].Soa; !reflect.DeepEqual(got, defaults) {
		t.Errorf("without settings the SOA is %s, want %s", describe(got), describe(defaults))
	}

	tofu.Write(`
resource "cadastre_zone" "home" {
  name = "home.example"
  soa = {
    primary_server = "ns1.home.example."
    mailbox        = "joe\\.north.home.example."
    refresh        = 1
    retry          = 2
    expire         = 3
    negative_ttl   = 0
    ttl            = 5
  }
}
`)
	tofu.Apply()
	primary, mailbox := "ns1.home.example.", `joe\.north.home.example.`
	numbers := []int32{1, 2, 3, 0, 5}
	want := &client.SOA{PrimaryServer: &primary, Mailbox: &mailbox, Refresh: &numbers[0], Retry: &numbers[1], Expire: &numbers[2], NegativeTtl: &numbers[3], Ttl: &numbers[4]}
	if got := listZones(t, node)[0].Soa; !reflect.DeepEqual(got, want) {
		t.Errorf("the SOA is %s, want %s", describe(got), describe(want))
	}

	tofu.Write(`
resource "cadastre_zone" "home" {
  name = "home.example"
  soa  = { refresh = 1 }
}
`)
	tofu.Apply()
	primary, defaults.Refresh = "home.example", &numbers[0]
	if got := listZones(t, node)[0].Soa; !reflect.DeepEqual(got, defaults) {
		t.Errorf("after settings are removed the SOA is %s, want %s", describe(got), describe(defaults))
	}
}

func TestTofuPlansToRestoreWhatWasChangedOutsideIt(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	tofu.Apply()
	api := node.AdminClient()
	zone := listZones(t, node)[0]
	set := listRecordSets(t, node, zone.Id)[0]

	if _, err := api.ReplaceRecordSetWithResponse(t.Context(), zone.Id, set.Id, recordSet("www.home.example", "A", 60, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.www": "update"})

	if _, err := api.DeleteRecordSetWithResponse(t.Context(), zone.Id, set.Id); err != nil {
		t.Fatal(err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.www": "create"})
	tofu.Apply()

	if _, err := api.DeleteZoneWithResponse(t.Context(), zone.Id, nil); err != nil {
		t.Fatal(err)
	}
	requirePlan(t, tofu, map[string]string{"cadastre_zone.home": "create", "cadastre_record_set.www": "create"})
	tofu.Apply()

	if _, err := api.DeleteZoneWithResponse(t.Context(), listZones(t, node)[0].Id, nil); err != nil {
		t.Fatal(err)
	}
	tofu.MustRun("destroy", "-auto-approve", "-refresh=false")
}

func TestTofuShowsWhyTheAPIRefusedAndWhichAttribute(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	tofu.Apply()
	createRecordSet(t, node, listZones(t, node)[0].Id, recordSet("taken.home.example", "A", 60, "192.0.2.1"))

	other := func(old, new string) string {
		return homeZone + www + strings.Replace(strings.Replace(www, `"www"`, `"other"`, 1), old, new, 1)
	}
	for _, test := range []struct {
		name, config, address, code, reason string
	}{
		{"a value", other(`"192.0.2.11"`, `"192.0.2"`), "cadastre_record_set.other", "values ", `"192.0.2" is not a valid A value: expected an IPv4 address`},
		{"a TTL", other("300", "-1"), "cadastre_record_set.other", "ttl ", "cannot be negative"},
		{"a type", other(`"A"`, `"BOGUS"`), "cadastre_record_set.other", "type ", "\"BOGUS\" is not a supported record type"},
		{"a name outside the zone", other("www.home.example", "www.elsewhere.example"), "cadastre_record_set.other", "name ", "not in the zone"},
		{"a name that is taken", other("www.home", "taken.home"), "cadastre_record_set.other", "name ", "already has a A record set"},
		{"an unknown zone", other("cadastre_zone.home.id", `"none"`), "cadastre_record_set.other", "zone_id ", `no zone with the ID "none"`},
		{"an invalid new name", homeZone + strings.Replace(www, "www.home", "www..home", 1), "cadastre_record_set.www", "name ", "empty label"},
		{"an SOA setting", strings.Replace(homeZone, "}", "  soa = { primary_server = \"a..b\" }\n}", 1) + www, "cadastre_zone.home", "soa ", "soa.primary_server: \"a..b\" is not a domain name: it has an empty label"},
	} {
		tofu.Write(test.config)
		errs := tofu.Refused("apply", "-auto-approve")
		if len(errs) != 1 {
			t.Errorf("%s: %d errors: %+v", test.name, len(errs), errs)
			continue
		}
		if got := errs[0]; got.Address != test.address || !strings.HasPrefix(strings.TrimSpace(got.Snippet.Code), test.code) || !strings.Contains(got.Detail, test.reason) {
			t.Errorf("%s: %+v", test.name, got)
		}
	}
	if got := resolve(t, node, "www.home.example."); len(got) != 2 {
		t.Errorf("after refused changes the answer is %q", got)
	}
}

func TestTofuKeepsAnObjectWhoseReplacementIsInvalid(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	tofu.Apply()
	for _, test := range []struct{ name, config, address, reason string }{
		{"a type", homeZone + strings.Replace(www, "\"A\"", "\"a\"", 1), "cadastre_record_set.www", `"a" is not a supported record type`},
		{"values of another type", homeZone + strings.Replace(www, "\"A\"", "\"AAAA\"", 1), "cadastre_record_set.www", "is not a valid AAAA value"},
		{"a new name and a bad value", homeZone + strings.NewReplacer("www.home", "web.home", "192.0.2.11", "x").Replace(www), "cadastre_record_set.www", `"x" is not a valid A value`},
		{"a new zone with a bad SOA", strings.NewReplacer("home.example", "lab.example", "}", "  soa = { refresh = -1 }\n}").Replace(homeZone) + www, "cadastre_zone.home", "soa.refresh: it cannot be negative"},
	} {
		tofu.Write(test.config)
		if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || errs[0].Address != test.address || !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("%s: %+v", test.name, errs)
		}
	}
	if got := resolve(t, node, "www.home.example."); len(got) != 2 {
		t.Errorf("the answer is %q", got)
	}
}

func TestTofuPlansWithValuesThatAreNotKnownYet(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	tofu.Apply()
	config := func(refresh, value string) string {
		return `
resource "terraform_data" "input" {
  input = { name = "lab.example", refresh = ` + refresh + `, value = "` + value + `" }
}
resource "cadastre_zone" "home" {
  name = terraform_data.input.output.name
  soa  = { refresh = terraform_data.input.output.refresh }
}
` + strings.NewReplacer(`"www.home.example"`, `"www.${terraform_data.input.output.name}"`, `"192.0.2.10"`, "terraform_data.input.output.value").Replace(www)
	}
	tofu.Write(config("7", "192.0.2.12"))
	requirePlan(t, tofu, map[string]string{"terraform_data.input": "create", "cadastre_zone.home": "delete create", "cadastre_record_set.www": "delete create"})
	tofu.Apply()
	if got := listZones(t, node); len(got) != 1 || got[0].Name != "lab.example" || *got[0].Soa.Refresh != 7 || *got[0].Soa.PrimaryServer != "lab.example" {
		t.Errorf("the zones are %s", describe(got))
	}
	if got := resolve(t, node, "www.lab.example."); !slices.Equal(got, []string{"www.lab.example. 300 A 192.0.2.11", "www.lab.example. 300 A 192.0.2.12"}) {
		t.Errorf("the answer is %q", got)
	}

	for _, test := range []struct{ name, config, address, code, reason string }{
		{"an SOA setting", config("-1", "192.0.2.12"), "cadastre_zone.home", "soa ", "soa.refresh"},
		{"a value", config("7", "x"), "cadastre_record_set.www", "values ", `"x" is not a valid A value`},
	} {
		tofu.Write(test.config)
		if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || errs[0].Address != test.address || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) || !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("%s: %+v", test.name, errs)
		}
	}
}

func TestTofuDoesNotAdoptWhatExists(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || errs[0].Address != "cadastre_zone.home" || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating the same zone: %+v", errs)
	}
	tofu.MustRun("import", "cadastre_zone.home", "home.example")
	for _, test := range []struct {
		values []string
		reason string
	}{
		{[]string{"192.0.2.10", "192.0.2.11"}, "add a moved block"},
		{[]string{"192.0.2.11", "192.0.2.10"}, "already has a A record set"},
	} {
		set := createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 300, test.values...))
		if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || errs[0].Address != "cadastre_record_set.www" || !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("creating the same record set: %+v", errs)
		}
		if _, err := node.AdminClient().DeleteRecordSetWithResponse(t.Context(), zone.Id, set.Id); err != nil {
			t.Fatal(err)
		}
	}
	tofu.Apply()

	tofu.Write(homeZone + strings.Replace(www, "\"www\"", "\"web\"", 1) + `
moved {
  from = cadastre_record_set.www
  to   = cadastre_record_set.web
}
`)
	requirePlan(t, tofu, map[string]string{})
	tofu.Apply()
	if got := resolve(t, node, "www.home.example."); len(got) != 2 {
		t.Errorf("after renaming the block the answer is %q", got)
	}
}

func TestTofuNamesTheProviderSettingAtFault(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	otherConfig := harness.NewConfig(t)
	tofu.WriteFile("empty.pem", "")
	for _, test := range []struct{ name, variable, value, reason string }{
		{"no address", "CADASTRE_URL", "", "CADASTRE_URL"},
		{"an address without TLS", "CADASTRE_URL", "http://" + node.Address, "https://"},
		{"an address with a password", "CADASTRE_URL", "https://admin:secret@" + node.Address, "must not have a user name or password"},
		{"no password", "CADASTRE_PASSWORD", "", "CADASTRE_PASSWORD"},
		{"a wrong password", "CADASTRE_PASSWORD", "wrong", "valid credentials are required"},
		{"a CA file without certificates", "CADASTRE_CA_CERTIFICATE_FILE", tofu.Dir + "/empty.pem", "no PEM certificate"},
		{"another CA", "CADASTRE_CA_CERTIFICATE_FILE", otherConfig.Path("tls.crt"), "certificate signed by unknown authority"},
	} {
		good := map[string]string{"CADASTRE_URL": node.URL(), "CADASTRE_PASSWORD": harness.AdminPassword, "CADASTRE_CA_CERTIFICATE_FILE": node.Config.Path("tls.crt")}
		tofu.Setenv(test.variable, test.value)
		if errs := tofu.Refused("apply", "-auto-approve"); !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("%s: %+v", test.name, errs)
		}
		tofu.Setenv(test.variable, good[test.variable])
	}
	if zones := listZones(t, node); len(zones) != 0 {
		t.Errorf("there are zones: %+v", zones)
	}

	tofu.Setenv("CADASTRE_URL", "")
	tofu.Setenv("CADASTRE_PASSWORD", "")
	tofu.Setenv("CADASTRE_CA_CERTIFICATE_FILE", "")
	inBlock := homeZone + `
provider "cadastre" {
  url                 = "` + node.URL() + `"
  password            = "` + harness.AdminPassword + `"
  ca_certificate_file = "` + node.Config.Path("tls.crt") + `"
}
`
	const unknown = `
resource "terraform_data" "node" {
  input = "%s"
}
`
	urlFromResource := strings.Replace(inBlock, `"`+node.URL()+`"`, "terraform_data.node.output", 1) + fmt.Sprintf(unknown, node.URL())
	for _, test := range []struct{ name, config, code, reason string }{
		{"an address without TLS", strings.Replace(inBlock, "https://", "http://", 1), "url ", "https://"},
		{"an empty password", strings.Replace(inBlock, harness.AdminPassword, "", 1), "password ", "CADASTRE_PASSWORD"},
		{"a CA file without certificates", strings.Replace(inBlock, node.Config.Path("tls.crt"), tofu.Dir+"/empty.pem", 1), "ca_certificate_file ", "no PEM certificate"},
		{"an address that is not known yet", urlFromResource, "url ", "url depends on something that OpenTofu has not created"},
	} {
		tofu.Write(test.config)
		if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) || !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("%s in the provider block: %+v", test.name, errs)
		}
	}
	tofu.MustRun("apply", "-auto-approve", "-target=terraform_data.node")
	tofu.Apply()
}

func TestTofuTrustsOnlyAnswersOfTheAPI(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	tofu.Apply()

	var leaked atomic.Bool
	plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer plain.Close()
	var answer atomic.Value
	stranger := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer.Load().(http.HandlerFunc)(w, r)
	}))
	stranger.TLS = serverTLS(t, node)
	stranger.StartTLS()
	defer stranger.Close()
	tofu.Setenv("CADASTRE_URL", stranger.URL)

	for name, handler := range map[string]http.HandlerFunc{
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
		},
		"a 404": http.NotFound,
		"other JSON": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("{\"status\":\"ok\"}"))
		},
	} {
		answer.Store(handler)
		for _, command := range [][]string{{"plan"}, {"destroy", "-auto-approve", "-refresh=false"}} {
			if errs := tofu.Refused(command...); !strings.Contains(errs[0].Detail, "not as Cadastre's API does") {
				t.Errorf("%s, %s: %+v", name, command[0], errs)
			}
		}
	}
	if leaked.Load() {
		t.Error("the password was sent without TLS")
	}
	tofu.Setenv("CADASTRE_URL", node.URL())
	tofu.RequireEmptyPlan()
}

func TestTofuImportsTheRootZoneByName(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, strings.Replace(homeZone, "home.example", ".", 1))
	createZone(t, node, client.ZoneSettings{Name: "."})
	tofu.MustRun("import", "cadastre_zone.home", ".")
	tofu.RequireEmptyPlan()
}

func TestTofuImportsWhatExists(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+www)
	refresh := int32(1)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example", Soa: &client.SOA{Refresh: &refresh}})
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 300, "192.0.2.10", "192.0.2.11"))
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "TXT", 300, `"x"`))
	spaced := createRecordSet(t, node, zone.Id, recordSet("My Printer/2.home.example", "A", 300, "192.0.2.12"))
	tofu.Write(strings.Replace(homeZone, "}", "  soa = { refresh = 1 }\n}", 1) + www + `
resource "cadastre_record_set" "printer" {
  zone_id = cadastre_zone.home.id
  name    = "My Printer/2.home.example"
  type    = "A"
  ttl     = 300
  values  = ["192.0.2.12"]
}
`)
	tofu.MustRun("import", "cadastre_zone.home", "Home.Example.")
	tofu.MustRun("import", "cadastre_record_set.www", "home.example www.home.example A")
	tofu.MustRun("import", "cadastre_record_set.printer", zone.Id+" "+`my\032printer/2.home.example. A`)
	tofu.RequireEmptyPlan()

	tofu.MustRun("state", "rm", "cadastre_zone.home", "cadastre_record_set.printer")
	tofu.MustRun("import", "cadastre_zone.home", zone.Id)
	tofu.MustRun("import", "cadastre_record_set.printer", zone.Id+" "+spaced.Id)
	tofu.RequireEmptyPlan()

	tofu.MustRun("state", "rm", "cadastre_zone.home", "cadastre_record_set.www")
	for _, test := range []struct{ address, id, reason string }{
		{"cadastre_zone.home", "none.example", `no zone with the name "none.example"`},
		{"cadastre_record_set.www", "none.example www.home.example A", `no zone with the name "none.example"`},
		{"cadastre_record_set.www", "home.example www.home.example MX", "no MX record set"},
		{"cadastre_record_set.www", "home.example", "ZONE NAME TYPE"},
	} {
		result := tofu.Run("import", "-no-color", test.address, test.id)
		if result.Code == 0 || !strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(result.Stderr, "│", "")), " "), test.reason) {
			t.Errorf("importing %q exited with %d: %s", test.id, result.Code, result.Stderr)
		}
	}
}

func TestTofuWritesTheConfigurationOfWhatItImports(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, `
import {
  to = cadastre_zone.home
  id = "home.example"
}
import {
  to = cadastre_record_set.www
  id = "home.example www.home.example A"
}
`)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 300, "192.0.2.10"))
	tofu.MustRun("plan", "-generate-config-out=generated.tf")
	before := serial(t, node, zone.Id)
	tofu.Apply()
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("importing changed the zone: serial %d after %d", after, before)
	}
}

func TestTofuReadsZonesAndRecordSetsAsDataSources(t *testing.T) {
	t.Parallel()
	const reads = `
data "cadastre_zone" "home" {
  name = "Home.Example."
}
data "cadastre_record_set" "www" {
  zone_id = data.cadastre_zone.home.id
  name    = "WWW.home.example."
  type    = "A"
}
resource "cadastre_record_set" "copy" {
  zone_id = data.cadastre_zone.home.id
  name    = "copy.home.example"
  type    = data.cadastre_record_set.www.type
  ttl     = data.cadastre_zone.home.soa.negative_ttl
  values  = data.cadastre_record_set.www.values
}
output "owners" {
  value = [data.cadastre_zone.home.owner, data.cadastre_record_set.www.owner]
}
`
	node, tofu := startWithTofu(t, reads)
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `no zone with the name "Home.Example."`) || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "name ") {
		t.Errorf("without the zone: %+v", errs)
	}
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	tofu.Write(strings.Replace(reads, "data.cadastre_zone.home.id", `"none"`, 1))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `no zone with the ID "none"`) || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "zone_id ") {
		t.Errorf("with an unknown zone: %+v", errs)
	}
	tofu.Write(reads)
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, `no A record set for "WWW.home.example."`) {
		t.Errorf("without the record set: %+v", errs)
	}
	requireStatus(t, "creating the record set", http.StatusCreated, "")(
		writer(t, node, "other").CreateRecordSetWithResponse(t.Context(), zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.10")))
	tofu.Apply()
	var got []*client.Owner
	if err := json.Unmarshal([]byte(tofu.MustRun("output", "-json", "owners")), &got); err != nil {
		t.Fatal(err)
	}
	if want := []*client.Owner{emergencyAdmin, tokenOwner("other")}; !reflect.DeepEqual(got, want) {
		t.Errorf("the owners are %s, want %s", describe(got), describe(want))
	}
	if got := resolve(t, node, "copy.home.example."); !slices.Equal(got, []string{"copy.home.example. 300 A 192.0.2.10"}) {
		t.Errorf("the answer is %q", got)
	}
}

func TestTofuSwitchesAZoneBetweenAuthoritativeAndOverlay(t *testing.T) {
	t.Parallel()
	overlay := strings.Replace(homeZone, "}", "  overlay = true\n}", 1)
	node, tofu := startWithTofu(t, homeZone)
	requireOverlay := func(want bool) {
		t.Helper()
		if got := listZones(t, node); len(got) != 1 || *got[0].Overlay != want {
			t.Errorf("the zones are %s, want overlay %v", describe(got), want)
		}
	}
	tofu.Apply()
	requireOverlay(false)
	tofu.Write(overlay)
	requirePlan(t, tofu, map[string]string{"cadastre_zone.home": "update"})
	tofu.Apply()
	requireOverlay(true)

	tofu.MustRun("state", "rm", "cadastre_zone.home")
	tofu.MustRun("import", "cadastre_zone.home", "home.example")
	tofu.RequireEmptyPlan()

	tofu.Write(overlay + `
data "cadastre_zone" "home" {
  name = "home.example"
}
resource "terraform_data" "check" {
  lifecycle {
    precondition {
      condition     = data.cadastre_zone.home.overlay
      error_message = "The data source does not show an overlay."
    }
  }
}
`)
	tofu.Apply()

	tofu.Write(homeZone)
	tofu.Apply()
	requireOverlay(false)
}
