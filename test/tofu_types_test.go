package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

// typedSets has one record set for each typed field, with what the API then holds.
var typedSets = []struct {
	recordType, field string
	values            []string
}{
	{"A", `a = ["192.0.2.1", "192.0.2.2"]`, []string{"192.0.2.1", "192.0.2.2"}},
	{"AAAA", `aaaa = ["2001:DB8::1"]`, []string{"2001:DB8::1"}},
	{"CNAME", `cname = "HP Printer.home.example."`, []string{`HP\032Printer.home.example.`}},
	{"MX", `mx = [{ preference = 10, exchange = "mail.home.example." }, { preference = 0, exchange = "." }]`, []string{"0 .", "10 mail.home.example."}},
	{"SRV", `srv = [{ priority = 0, weight = 5, port = 5060, target = "sip.home.example." }]`, []string{"0 5 5060 sip.home.example."}},
	{"TXT", `txt = ["v=spf1 -all", "say \"é\"; a\\b", "` + strings.Repeat("a", 300) + `"]`, []string{`"` + strings.Repeat("a", 255) + `" "` + strings.Repeat("a", 45) + `"`, `"say \"\195\169\"; a\\b"`, `"v=spf1 -all"`}},
	{"CAA", `caa = [{ flags = 0, tag = "issue", value = "ca.example; policy=\"ev\"" }]`, []string{`0 issue "ca.example; policy=\"ev\""`}},
}

func block(name, settings string) string {
	return fmt.Sprintf("resource \"cadastre_record_set\" %q {\n  zone_id = cadastre_zone.home.id\n  name = \"%s.home.example\"\n  ttl = 60\n  %s\n}\n", name, name, settings)
}

func TestTofuTypedFieldsAreAnotherViewOfTheValues(t *testing.T) {
	t.Parallel()
	typed, generic := homeZone, homeZone
	for _, set := range typedSets {
		typed += block(strings.ToLower(set.recordType), set.field)
		values, _ := json.Marshal(set.values)
		generic += block(strings.ToLower(set.recordType), fmt.Sprintf("type = %q\n  values = %s", set.recordType, values))
	}
	node, tofu := startWithTofu(t, typed)
	tofu.Apply()
	stored := listRecordSets(t, node, listZones(t, node)[0].Id)
	for _, set := range typedSets {
		i := slices.IndexFunc(stored, func(s client.RecordSet) bool { return s.Type == set.recordType })
		if i < 0 {
			t.Errorf("there is no %s record set", set.recordType)
			continue
		}
		if got := slices.Sorted(slices.Values(stored[i].Values)); !slices.Equal(got, set.values) {
			t.Errorf("%s holds %q, want %q", set.field, got, set.values)
		}
	}
	long := ask(t, node, "tcp", question{name: "txt.home.example.", recordType: dnsmessage.TypeTXT}).Answers
	if !slices.ContainsFunc(long, func(r dnsmessage.Resource) bool {
		strs := r.Body.(*dnsmessage.TXTResource).TXT
		return len(strs) == 2 && len(strs[0]) == 255 && strings.Join(strs, "") == strings.Repeat("a", 300)
	}) {
		t.Errorf("the long text is not split in DNS: %q", show(long))
	}

	tofu.Write(generic)
	requirePlan(t, tofu, map[string]string{})
	tofu.Write(typed)
	requirePlan(t, tofu, map[string]string{})
}

func TestTofuTypedFieldsKeepTheEscapesOfNames(t *testing.T) {
	t.Parallel()
	names := []string{`HP\032Printer.home.example.`, `a\092046b.home.example.`, `a\092b.home.example.`, `caf\195\169.home.example.`}
	typed, generic := homeZone, homeZone
	var cnames, mx, srv, mxValues, srvValues []string
	for i, name := range names {
		alias := fmt.Sprintf("cname%d", i)
		typed += block(alias, "cname = "+describe(name))
		generic += block(alias, "type = \"CNAME\"\n  values = "+describe([]string{name}))
		cnames = append(cnames, "cadastre_record_set."+alias+".cname")
		mx = append(mx, fmt.Sprintf("{ preference = 10, exchange = %s }", describe(name)))
		srv = append(srv, fmt.Sprintf("{ priority = 0, weight = 5, port = 5060, target = %s }", describe(name)))
		mxValues = append(mxValues, "10 "+name)
		srvValues = append(srvValues, "0 5 5060 "+name)
	}
	typed += block("mx", "mx = ["+strings.Join(mx, ", ")+"]") + block("srv", "srv = ["+strings.Join(srv, ", ")+"]")
	generic += block("mx", "type = \"MX\"\n  values = "+describe(mxValues)) + block("srv", "type = \"SRV\"\n  values = "+describe(srvValues))
	output := `
output "names" {
  value = {
    cname = [` + strings.Join(cnames, ", ") + `]
    mx    = cadastre_record_set.mx.mx[*].exchange
    srv   = cadastre_record_set.srv.srv[*].target
  }
}
`
	_, tofu := startWithTofu(t, generic+output)
	tofu.Apply()
	var shown map[string][]string
	if err := json.Unmarshal([]byte(tofu.MustRun("output", "-json", "names")), &shown); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"cname", "mx", "srv"} {
		if got := slices.Sorted(slices.Values(shown[field])); !slices.Equal(got, names) {
			t.Errorf("%s shows %q, want %q", field, got, names)
		}
	}
	tofu.Write(typed + output)
	tofu.RequireEmptyPlan()
}

func TestTofuImportsRecordSetsIntoTypedFields(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	config, imports := homeZone, "import {\n  to = cadastre_zone.home\n  id = \"home.example\"\n}\n"
	for _, set := range typedSets {
		name := strings.ToLower(set.recordType)
		createRecordSet(t, node, zone.Id, recordSet(name+".home.example", set.recordType, 60, set.values...))
		config += block(name, set.field)
		imports += fmt.Sprintf("import {\n  to = cadastre_record_set.%s\n  id = \"home.example %s.home.example %s\"\n}\n", name, name, set.recordType)
	}
	createRecordSet(t, node, zone.Id, recordSet("binary.home.example", "TXT", 60, `"\255"`))
	createRecordSet(t, node, zone.Id, recordSet("joined.home.example", "TXT", 60, `"a" "b"`, `"ab"`))
	createRecordSet(t, node, zone.Id, recordSet("tlsa.home.example", "TLSA", 60, "3 1 1 "+digest32))
	before := serial(t, node, zone.Id)

	t.Run("written by hand", func(t *testing.T) {
		tofu := harness.NewTofu(t, node)
		tofu.Write(config + imports)
		tofu.Apply()
	})
	t.Run("written by tofu", func(t *testing.T) {
		tofu := harness.NewTofu(t, node)
		for name, recordType := range map[string]string{"binary": "TXT", "joined": "TXT", "tlsa": "TLSA"} {
			imports += fmt.Sprintf("import {\n  to = cadastre_record_set.%s\n  id = \"home.example %s.home.example %s\"\n}\n", name, name, recordType)
		}
		tofu.Write(imports)
		tofu.MustRun("plan", "-generate-config-out=generated.tf")
		tofu.Apply()
		if t.Failed() {
			generated, _ := os.ReadFile(filepath.Join(tofu.Dir, "generated.tf"))
			t.Logf("%s", generated)
		}
	})
	if after := serial(t, node, zone.Id); after != before {
		t.Errorf("importing changed the zone: serial %d after %d", after, before)
	}
}

func TestTofuPlansNothingForAnotherSpellingOfAValue(t *testing.T) {
	t.Parallel()
	configuration := func(values ...string) string {
		config := homeZone
		for i, settings := range values {
			config += block(fmt.Sprintf("set%d", i), settings)
		}
		return config
	}
	node, tofu := startWithTofu(t, configuration(
		`type = "AAAA"
  values = ["2001:db8::1", "2001:db8::2"]`,
		`type = "HTTPS"
  values = ["1 . alpn=h2 port=443"]`,
		`mx = [{ preference = 10, exchange = "mail.home.example." }]`,
		`type = "TXT"
  values = ["\"a\" \"b\""]`,
	))
	tofu.Apply()
	other := []string{
		`aaaa = ["2001:DB8:0::2", "2001:DB8:0::1"]`,
		`type = "HTTPS"
  values = ["1 . port=443 alpn=\"h2\""]`,
		`type = "MX"
  values = ["010 MAIL.home.example."]`,
		`txt = ["ab"]`,
	}
	zone := listZones(t, node)[0].Id
	before := listRecordSets(t, node, zone)
	tofu.Write(configuration(other...))
	requirePlan(t, tofu, map[string]string{})

	tofu.Write(strings.Replace(configuration(other...), "ttl = 60", "ttl = 61", 1))
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.set0": "update"})
	tofu.Apply()
	after := listRecordSets(t, node, zone)
	if after[0].Ttl != 61 || !slices.Equal(after[0].Values, before[0].Values) {
		t.Errorf("a new TTL changed %+v to %+v", before[0], after[0])
	}

	tofu.Write(strings.Replace(configuration(other...), `["ab"]`, `["abc"]`, 1))
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.set0": "update", "cadastre_record_set.set3": "update"})
	tofu.Apply()
	if got := show(ask(t, node, "udp", question{name: "set3.home.example.", recordType: dnsmessage.TypeTXT}).Answers); !slices.Equal(got, []string{`set3.home.example. 60 TXT ["abc"]`}) {
		t.Errorf("the changed text answers %q", got)
	}
	tofu.Write(strings.Replace(configuration(other...), `["ab"]`, `["ab"]`+"\n  type = \"TXT\"", 1))
	tofu.Apply()
}

func TestTofuSplitsLongTextsByTheirBytes(t *testing.T) {
	t.Parallel()
	const (
		quotes = `"\`
		accent = "é"
	)
	// The accent has bytes 255 and 256, and every byte before it but 'a' is escaped.
	front := strings.Repeat(quotes, 100) + strings.Repeat("a", 54)
	text := front + accent + strings.Repeat(quotes, 20)
	first, rest := front+accent[:1], accent[1:]+strings.Repeat(quotes, 20)

	escape := strings.NewReplacer(`"`, `\"`, `\`, `\\`, "\xc3", `\195`, "\xa9", `\169`)
	typed, _ := json.Marshal([]string{text})
	generic, _ := json.Marshal([]string{`"` + escape.Replace(front) + `\195\169` + escape.Replace(strings.Repeat(quotes, 20)) + `"`})
	node, tofu := startWithTofu(t, homeZone+
		block("typed", "txt = "+string(typed))+
		block("generic", "type = \"TXT\"\n  values = "+string(generic)))
	tofu.Apply()
	for _, name := range []string{"typed", "generic"} {
		answers := ask(t, node, "tcp", question{name: name + ".home.example.", recordType: dnsmessage.TypeTXT}).Answers
		if len(answers) != 1 || !slices.Equal(answers[0].Body.(*dnsmessage.TXTResource).TXT, []string{first, rest}) {
			t.Errorf("%s answers %q, want the strings %q and %q", name, show(answers), first, rest)
		}
	}

	config := homeZone + "import {\n  to = cadastre_zone.home\n  id = \"home.example\"\n}\n"
	for _, name := range []string{"typed", "generic"} {
		config += block(name, "txt = "+string(typed)) +
			fmt.Sprintf("import {\n  to = cadastre_record_set.%s\n  id = \"home.example %s.home.example TXT\"\n}\n", name, name)
	}
	importing := harness.NewTofu(t, node)
	importing.Write(config)
	before := serial(t, node, listZones(t, node)[0].Id)
	importing.Apply()
	if after := serial(t, node, listZones(t, node)[0].Id); after != before {
		t.Errorf("importing the texts changed the zone: serial %d after %d", after, before)
	}
}

func TestTofuPlansOnlyOtherValuesThatTheAPIWrote(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+
		block("mail", `mx = [{ preference = 10, exchange = "mail.home.example." }]`)+
		block("host", `aaaa = ["2001:db8::1", "2001:db8::2"]`))
	tofu.Apply()
	zone := listZones(t, node)[0].Id
	replace := func(name, recordType string, values ...string) {
		t.Helper()
		sets := listRecordSets(t, node, zone)
		i := slices.IndexFunc(sets, func(s client.RecordSet) bool { return s.Type == recordType })
		if i < 0 {
			t.Fatalf("there is no %s record set in %+v", recordType, sets)
		}
		response, err := node.AdminClient().ReplaceRecordSetWithResponse(t.Context(), zone, sets[i].Id, recordSet(name, recordType, 60, values...))
		if err != nil {
			t.Fatal(err)
		}
		if response.JSON200 == nil || !slices.Equal(response.JSON200.Values, values) {
			t.Fatalf("replacing answered %s: %s", response.Status(), response.Body)
		}
	}
	replace("mail.home.example", "MX", "010 MAIL.home.example.")
	replace("host.home.example", "AAAA", "2001:DB8:0::2", "2001:DB8:0::1")
	requirePlan(t, tofu, map[string]string{})

	replace("mail.home.example", "MX", "20 mail.home.example.")
	replace("host.home.example", "AAAA", "2001:db8::3")
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.mail": "update", "cadastre_record_set.host": "update"})
	tofu.Apply()
	if got := show(ask(t, node, "udp", question{name: "mail.home.example.", recordType: dnsmessage.TypeMX}).Answers); len(got) != 1 || !strings.Contains(got[0], "10 mail.home.example.") {
		t.Errorf("after the update the answer is %q", got)
	}
}

func TestTofuReplacesARecordSetWhoseTypedFieldBecomesAnother(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+block("www", `a = ["192.0.2.1"]`))
	tofu.Apply()
	tofu.Write(homeZone + block("www", `cname = "web.home.example."`))
	requirePlan(t, tofu, map[string]string{"cadastre_record_set.www": "delete create"})
	tofu.Apply()
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 60 CNAME web.home.example."}) {
		t.Errorf("the answer is %q", got)
	}
}

func TestTofuNamesTheTypedFieldAtFault(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone)
	tofu.Apply()
	zone := listZones(t, node)[0].Id
	createRecordSet(t, node, zone, recordSet("test.home.example", "TXT", 60, `"x"`))
	for _, test := range []struct{ name, settings, code, reason string }{
		{"no value", ``, "resource ", "Set values with type, or one of a, aaaa, caa, cname, mx, srv and txt"},
		{"no type", `values = ["192.0.2.1"]`, "values ", "type"},
		{"two typed fields", "a = [\"192.0.2.1\"]\n  mx = [{ preference = 1, exchange = \"a.example.\" }]", "mx ", "a and mx"},
		{"another type", "a = [\"192.0.2.1\"]\n  type = \"AAAA\"", "type ", "a makes the type A"},
		{"other values", "a = [\"192.0.2.1\"]\n  type = \"A\"\n  values = [\"192.0.2.2\"]", "values ", "differ"},
		{"an empty field", `a = []`, "a ", "at least one value"},
		{"a bad address", `a = ["192.0.2"]`, "a ", "expected an IPv4 address"},
		{"a short name", `cname = "www"`, "cname ", "trailing dot"},
		{"a number out of range", `srv = [{ priority = 0, weight = 0, port = 70000, target = "a.example." }]`, "srv ", "a port"},
		{"a tag", `caa = [{ flags = 0, tag = "is sue", value = "x" }]`, "caa ", "letters and digits"},
		{"a refused type", "type = \"SOA\"\n  values = [\"x\"]", "type ", "soa settings"},
		{"a type that cannot be there", `cname = "a.example."`, "cname ", `"test.home.example." cannot have a CNAME, because it has other record sets: TXT`},
	} {
		tofu.Write(homeZone + block("test", test.settings))
		errs := tofu.Refused("apply", "-auto-approve")
		if len(errs) != 1 || errs[0].Address != "cadastre_record_set.test" || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), test.code) || !strings.Contains(errs[0].Detail, test.reason) {
			t.Errorf("%s: %+v", test.name, errs)
		}
	}
}

func TestTofuRefusesANullInATypedField(t *testing.T) {
	t.Parallel()
	_, tofu := startWithTofu(t, homeZone)
	for _, field := range []string{"a", "aaaa", "caa", "mx", "srv", "txt"} {
		tofu.Write(homeZone + block("test", field+" = [null]"))
		errs := tofu.Refused("plan")
		if !slices.ContainsFunc(errs, func(e harness.Diagnostic) bool { return strings.Contains(e.Detail, `"" is not a valid`) }) {
			t.Errorf("%s: %+v", field, errs)
		}
	}
}

func TestTofuPlansTypedFieldsThatAreNotKnownYet(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+block("www", `a = ["192.0.2.1"]`))
	tofu.Apply()
	id := listRecordSets(t, node, listZones(t, node)[0].Id)[0].Id
	config := func(value string) string {
		return `
resource "terraform_data" "input" {
  input = ["` + value + `"]
}
` + homeZone + block("www", `a = terraform_data.input.output`)
	}
	tofu.Write(config("192.0.2.2"))
	requirePlan(t, tofu, map[string]string{"terraform_data.input": "create", "cadastre_record_set.www": "update"})
	tofu.Apply()
	if got := listRecordSets(t, node, listZones(t, node)[0].Id); len(got) != 1 || got[0].Id != id || !slices.Equal(got[0].Values, []string{"192.0.2.2"}) {
		t.Errorf("the record sets are %+v", got)
	}
	tofu.Write(config("x"))
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "expected an IPv4 address") || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "a ") {
		t.Errorf("a bad value: %+v", errs)
	}
}

func TestTofuDataSourceHasTheTypedFields(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, `
data "cadastre_zone" "home" {
  name = "home.example"
}
data "cadastre_record_set" "mx" {
  zone_id = data.cadastre_zone.home.id
  name    = "home.example"
  type    = "MX"
}
output "exchange" {
  value = one(data.cadastre_record_set.mx.mx).exchange
}
`)
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	createRecordSet(t, node, zone.Id, recordSet("home.example", "MX", 60, "10 mail.home.example."))
	tofu.Apply()
	if got := strings.TrimSpace(tofu.MustRun("output", "-raw", "exchange")); got != "mail.home.example." {
		t.Errorf("the exchange is %q", got)
	}
}

func TestTofuPlansATypedFieldBesideATypeThatIsNotKnownYet(t *testing.T) {
	t.Parallel()
	config := func(recordType, address string) string {
		return `
resource "terraform_data" "input" {
  input = "` + recordType + `"
}
` + homeZone + block("www", `a = ["`+address+`"]
  type = terraform_data.input.output`)
	}
	node, tofu := startWithTofu(t, config("A", "192.0.2.1"))
	tofu.Apply()
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 60 A 192.0.2.1"}) {
		t.Errorf("the answer is %q", got)
	}
	tofu.Write(config("AAAA", "192.0.2.1"))
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "a makes the type A") {
		t.Errorf("another type: %+v", errs)
	}
}

func TestTofuReplacesARecordSetWhoseTypeIsNotKnownYet(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, homeZone+block("www", "type = \"A\"\n  values = [\"192.0.2.1\"]"))
	tofu.Apply()
	tofu.Write(`
resource "terraform_data" "input" {
  input = "A"
}
` + homeZone + block("www", `type = terraform_data.input.output
  values = ["192.0.2.1"]`))
	requirePlan(t, tofu, map[string]string{"terraform_data.input": "create", "cadastre_record_set.www": "delete create"})
	tofu.Apply()
	if got := resolve(t, node, "www.home.example."); !slices.Equal(got, []string{"www.home.example. 60 A 192.0.2.1"}) {
		t.Errorf("the answer is %q", got)
	}
	requirePlan(t, tofu, map[string]string{})
}
