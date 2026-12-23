package test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

func TestTransferHasEveryRecordOfTheZoneAndItsSerial(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithTransferKey(t)
	requireRecords(t, "an empty zone", key.transfer(t, node, transferRequest("home.example", dnsmessage.TypeAXFR)))

	reverse := createZone(t, node, client.ZoneSettings{Name: "2.0.192.in-addr.arpa"})
	below := createZone(t, node, client.ZoneSettings{Name: "lab.home.example"})
	createRecordSet(t, node, below.Id, recordSet("www.lab.home.example", "A", 60, "192.0.2.9"))
	withReverse := recordSet("Www.home.example", "A", 60, "192.0.2.1", "192.0.2.2")
	withReverse.ReverseRecords = new(true)
	for _, set := range []client.RecordSetSettings{
		withReverse,
		recordSet("home.example", "MX", 300, "10 mail.home.example."),
		recordSet("*.home.example", "CNAME", 60, "www.home.example."),
		// These are below a delegation, and one is hidden by another zone. RFC 5936,
		// section 3.5, wants both.
		recordSet("sub.home.example", "NS", 60, "ns.sub.home.example."),
		recordSet("ns.sub.home.example", "A", 60, "192.0.2.3"),
		recordSet("hidden.lab.home.example", "A", 60, "192.0.2.4"),
	} {
		createRecordSet(t, node, zone.Id, set)
	}
	want := []string{
		"Www.home.example. 60 A 192.0.2.1", "Www.home.example. 60 A 192.0.2.2", "home.example. 300 MX 10 mail.home.example.",
		"*.home.example. 60 CNAME www.home.example.", "sub.home.example. 60 NS ns.sub.home.example.",
		"ns.sub.home.example. 60 A 192.0.2.3", "hidden.lab.home.example. 60 A 192.0.2.4",
	}
	got := key.transfer(t, node, transferRequest("HOME.example", dnsmessage.TypeAXFR))
	requireRecords(t, "the zone", got, want...)
	soa := ask(t, node, "udp", question{name: "home.example.", recordType: dnsmessage.TypeSOA})
	if serial := soa.Answers[0].Body.(*dnsmessage.SOAResource).Serial; serial != got.serial {
		t.Errorf("the SOA record has the serial %d, and the transfer %d", serial, got.serial)
	}

	_, reverseKey := createUpdateKey(t, node, client.NewUpdateKey{Name: "reverse", Zones: []string{reverse.Name}, ZoneTransfers: new(true)})
	requireRecords(t, "the reverse zone", reverseKey.transfer(t, node, transferRequest(reverse.Name, dnsmessage.TypeAXFR)),
		"1.2.0.192.in-addr.arpa. 60 PTR Www.home.example.", "2.2.0.192.in-addr.arpa. 60 PTR Www.home.example.")
}

func TestLargeZoneIsTransferredInSignedMessages(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	zone := createZone(t, node, client.ZoneSettings{Name: "home.example"})
	want := createLargeZone(t, node, zone.Id)
	for _, algorithm := range []string{"hmac-sha256", "hmac-sha384", "hmac-sha512"} {
		_, key := createUpdateKey(t, node, client.NewUpdateKey{
			Name: algorithm, Algorithm: new(client.NewUpdateKeyAlgorithm(algorithm)), Zones: []string{"home.example"}, ZoneTransfers: new(true),
		})
		got := key.transfer(t, node, transferRequest("home.example", dnsmessage.TypeAXFR))
		requireRecords(t, algorithm, got, want...)
		if got.messages < 3 {
			t.Errorf("%s: the zone came in %d messages, so this test does not check what follows the first", algorithm, got.messages)
		}
	}
}

// A record can fill a whole message by itself, which leaves no room for others.
func TestLargestRecordIsTransferred(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithTransferKey(t)
	const parts = 254
	createRecordSet(t, node, zone.Id, recordSet("big.home.example", "TXT", 60, strings.TrimSpace(strings.Repeat(`"`+strings.Repeat("x", 255)+`" `, parts))))
	createRecordSet(t, node, zone.Id, recordSet("after.home.example", "A", 60, "192.0.2.1"))
	if got := key.transfer(t, node, transferRequest("home.example", dnsmessage.TypeAXFR)); len(got.records) != 2 {
		t.Errorf("the transfer has %d records", len(got.records))
	}
}

func TestIncrementalTransferGetsTheWholeZoneUnlessTheClientHasIt(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithTransferKey(t)
	requireRecords(t, "an empty zone", key.transfer(t, node, transferRequest("home.example", typeIXFR, rawSOA("home.example", 0))))
	createRecordSet(t, node, zone.Id, recordSet("www.home.example", "A", 60, "192.0.2.1"))
	current := uint32(serial(t, node, zone.Id))
	whole := "www.home.example. 60 A 192.0.2.1"

	got := key.transfer(t, node, transferRequest("home.example", typeIXFR, rawSOA("home.example", current-1)))
	requireRecords(t, "an older version", got, whole)
	// Serial numbers start again after the highest one (RFC 1982).
	got = key.transfer(t, node, transferRequest("home.example", typeIXFR, rawSOA("home.example", math.MaxUint32)))
	requireRecords(t, "a version from before the serial number wrapped", got, whole)

	onlySOA := func(what, network string, held uint32) {
		t.Helper()
		request, mac := key.sign(transferRequest("home.example", typeIXFR, rawSOA("home.example", held)))
		packet := exchange(t, network, node.DNSAddresses[0], request)
		if answer, _ := key.checkSigned(t, packet, mac, false); answer != (updateAnswer{signed: true}) {
			t.Errorf("%s: %+v", what, answer)
		}
		var m dnsmessage.Message
		if err := m.Unpack(packet); err != nil {
			t.Fatal(err)
		}
		if len(m.Answers) != 1 || m.Answers[0].Header.Type != dnsmessage.TypeSOA || m.Answers[0].Body.(*dnsmessage.SOAResource).Serial != current {
			t.Errorf("%s: got %q, want the SOA record with the serial %d", what, show(m.Answers), current)
		}
	}
	onlySOA("the same version", "tcp", current)
	onlySOA("a newer version", "tcp", current+1)
	// The client then asks again over TCP (RFC 1995, section 2).
	onlySOA("an older version over UDP", "udp", current-1)

	for what, held := range map[string][]rawRR{
		"no SOA record":           nil,
		"two SOA records":         {rawSOA("home.example", 1), rawSOA("home.example", 1)},
		"another record":          {addA("home.example", 1)},
		"the SOA of another zone": {rawSOA("lab.example", 1)},
	} {
		request, mac := key.sign(transferRequest("home.example", typeIXFR, held...))
		if got := key.exchange(t, node, "tcp", request, mac); got != (updateAnswer{code: codeFormErr, signed: true}) {
			t.Errorf("an IXFR with %s answered %+v", what, got)
		}
	}
}

func TestOnlyAKeyWithPermissionTransfersAZone(t *testing.T) {
	t.Parallel()
	node, _, key := startWithTransferKey(t)
	createZone(t, node, client.ZoneSettings{Name: "lab.example"})
	_, onlyUpdates := createUpdateKey(t, node, client.NewUpdateKey{Name: "updates", Zones: []string{"home.example"}})
	_, limited := createUpdateKey(t, node, client.NewUpdateKey{
		Name: "limited", Zones: []string{"home.example", "absent.example"}, Names: &[]string{"a.home.example"}, Types: &[]string{"A"}, ZoneTransfers: new(true),
	})
	key.update(t, node, "adding a record", updateOf("home.example", addA("www.home.example", 1)), codeSuccess)
	wrong := key
	wrong.secret = []byte("another secret of some length")
	unknown := key
	unknown.name = "nobody"
	old := key
	old.at = time.Now().Add(-time.Hour)
	unsigned := updateAnswer{code: codeRefused, signatureCode: noSignatureCode}
	refused := updateAnswer{code: codeRefused, signed: true}
	for _, recordType := range []dnsmessage.Type{dnsmessage.TypeAXFR, typeIXFR} {
		for _, test := range []struct {
			what   string
			signer *signer
			zone   string
			want   updateAnswer
		}{
			{"no signature", nil, "home.example", unsigned},
			{"no permission", &onlyUpdates, "home.example", refused},
			{"another zone", &key, "lab.example", refused},
			{"a name in the zone", &key, "www.home.example", refused},
			{"a zone that does not exist", &limited, "absent.example", updateAnswer{code: codeNotAuth, signed: true}},
			{"a wrong secret", &wrong, "home.example", updateAnswer{code: codeNotAuth, signatureCode: codeBadSig}},
			{"an unknown key", &unknown, "home.example", updateAnswer{code: codeNotAuth, signatureCode: codeBadKey}},
			{"an old signature", &old, "home.example", updateAnswer{code: codeNotAuth, signatureCode: codeBadTime, signed: true}},
		} {
			for _, network := range []string{"tcp", "udp"} {
				if network == "udp" && recordType == dnsmessage.TypeAXFR && test.want.code == codeNotAuth && test.want.signatureCode == 0 {
					continue // An AXFR over UDP is refused before anyone looks for the zone.
				}
				request, mac := transferRequest(test.zone, recordType, rawSOA(test.zone, 0)), []byte(nil)
				by := key
				if test.signer != nil {
					by = *test.signer
					request, mac = by.sign(request)
				}
				got := by.exchange(t, node, network, request, mac)
				got.serverTime = time.Time{}
				if got != test.want {
					t.Errorf("%s with %s over %s answered %+v, want %+v", recordType, test.what, network, got, test.want)
				}
			}
		}
	}
	request, mac := key.sign(transferRequest("home.example", dnsmessage.TypeAXFR))
	if got := key.exchange(t, node, "udp", request, mac); got != refused {
		t.Errorf("an AXFR over UDP answered %+v", got)
	}
	// The limits by name and type are for changes. A part of a zone is no zone.
	requireRecords(t, "a key with limits", limited.transfer(t, node, transferRequest("home.example", dnsmessage.TypeAXFR)), "www.home.example. 300 A 192.0.2.1")

	log := node.StopAndReadLog()
	for _, text := range []string{"a zone transfer was refused for its signature or form", `"key":"updates."`} {
		if strings.Count(log, text) != 1 {
			t.Errorf("the log does not have %s once: %s", text, log)
		}
	}
}

func TestClientOutsideClientAccessCannotTransfer(t *testing.T) {
	t.Parallel()
	node, _, key := startWithTransferKey(t)
	requireStatus(t, "setting client access", http.StatusCreated, "")(node.AdminClient().CreateClientAccessWithResponse(t.Context(), client.ClientAccessSettings{AllowedRanges: []string{"192.0.2.0/24"}}))
	request, _ := key.sign(transferRequest("home.example", dnsmessage.TypeAXFR))
	if got := key.exchange(t, node, "tcp", request, nil); got != (updateAnswer{code: codeRefused, signatureCode: noSignatureCode}) {
		t.Errorf("the transfer answered %+v", got)
	}
}

// Every change replaces all values of two names, so a mix of two versions has
// values that differ, or a serial that does not fit them.
func TestTransferIsOneVersionWhileChangesArrive(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithTransferKey(t)
	createLargeZone(t, node, zone.Id)
	version := func(n int) rawUpdate {
		value := fmt.Sprintf("version %d", n)
		return updateOf("home.example", deleteSet("a.home.example", dnsmessage.TypeTXT), addTXT("a.home.example", value),
			deleteSet("z.home.example", dnsmessage.TypeTXT), addTXT("z.home.example", value))
	}
	key.update(t, node, "the first version", version(0), codeSuccess)
	first := uint32(serial(t, node, zone.Id))
	var stop atomic.Bool
	changes, stopped := 0, make(chan struct{})
	go func() {
		defer close(stopped) // A failed update ends only this goroutine.
		for ; !stop.Load(); changes++ {
			key.update(t, node, "a change", version(changes+1), codeSuccess)
		}
	}()
	finish := func() { stop.Store(true); <-stopped }
	t.Cleanup(finish)
	seen := map[uint32]bool{}
	for range 40 {
		got := key.transfer(t, node, transferRequest("home.example", dnsmessage.TypeAXFR))
		seen[got.serial] = true
		for _, name := range []string{"a", "z"} {
			want := fmt.Sprintf(`%s.home.example. 300 TXT ["version %d"]`, name, got.serial-first)
			if !slices.Contains(got.records, want) {
				t.Errorf("the transfer with the serial %d does not have %s", got.serial, want)
			}
		}
	}
	finish()
	if changes < 2 || len(seen) < 2 {
		t.Errorf("only %d changes were made and %d versions seen, so this test checks nothing", changes, len(seen))
	}
}

// A client may ask for more, or close its side, before it has the zone.
func TestConnectionIsUsableDuringAndAfterATransfer(t *testing.T) {
	t.Parallel()
	node, zone, key := startWithTransferKey(t)
	want := createLargeZone(t, node, zone.Id)
	connection := dialTCP(t, node)
	type sent struct{ request, mac []byte }
	var together []sent
	for range 2 {
		request, mac := key.sign(transferRequest("home.example", dnsmessage.TypeAXFR))
		together = append(together, sent{request, mac})
		writeFrame(t, connection, request)
	}
	// The node may take either first.
	first, err := readFrame(connection)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first[:2], together[0].request[:2]) {
		slices.Reverse(together)
	}
	from := io.MultiReader(bytes.NewReader(append(binary.BigEndian.AppendUint16(nil, uint16(len(first))), first...)), connection)
	for _, s := range together {
		requireRecords(t, "one of two transfers", key.readTransfer(t, from, s.request, s.mac), want...)
	}
	query := question{name: "home.example.", recordType: dnsmessage.TypeSOA}.pack(t)
	writeFrame(t, connection, query)
	if packet, err := readFrame(connection); err != nil || binary.BigEndian.Uint16(packet) != 4242 {
		t.Errorf("a query after the transfers got %v", err)
	}
	request, mac := key.sign(transferRequest("home.example", dnsmessage.TypeAXFR))
	writeFrame(t, connection, request)
	if err := connection.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	requireRecords(t, "a transfer to a client that sends no more", key.readTransfer(t, connection, request, mac), want...)
	if _, err := readFrame(connection); err == nil {
		t.Error("something follows the transfer")
	}
}

func requireTool(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("this test needs %s, from the packages in .chainguard/ci.yaml: %v", name, err)
	}
	return path
}

func TestDigTransfersAZone(t *testing.T) {
	t.Parallel()
	dig := requireTool(t, "dig")
	node, zone, _ := startWithTransferKey(t)
	want := createLargeZone(t, node, zone.Id)
	host, port, _ := strings.Cut(node.DNSAddresses[0], ":")
	key := "hmac-sha256:external-dns:" + testSecret(1)
	for _, recordType := range []string{"AXFR", "IXFR=0"} {
		command := exec.CommandContext(t.Context(), dig, "-r", "@"+host, "-p", port, "-y", key, "+tcp", "+noall", "+answer", "+comments", "home.example", recordType)
		out, err := command.CombinedOutput()
		// dig ends well even if a signature is wrong, and says so in a comment.
		if text := string(out); err != nil || strings.Count(text, "\tTXT\t") != len(want) || strings.Count(text, "\tSOA\t") != 2 ||
			strings.Contains(text, "TSIG") || strings.Contains(text, "failed") {
			t.Errorf("dig %s: %v: %.2000s", recordType, err, text)
		}
	}
	out, err := exec.CommandContext(t.Context(), dig, "-r", "@"+host, "-p", port, "home.example", "AXFR").CombinedOutput()
	if !strings.Contains(string(out), "Transfer failed") {
		t.Errorf("dig without a key: %v: %s", err, out)
	}
}

const dnspythonTransfer = `
import sys, dns.query, dns.rdatatype, dns.tsigkeyring, dns.xfr, dns.zone
host, port, secret, kind = sys.argv[1:]
zone = dns.zone.Zone("home.example")
query, _ = dns.xfr.make_query(zone, serial=0 if kind == "AXFR" else 1, keyring=dns.tsigkeyring.from_text({"external-dns": secret}), keyalgorithm="hmac-sha256")
assert dns.rdatatype.to_text(query.question[0].rdtype) == kind
dns.query.inbound_xfr(host, zone, query, port=int(port), timeout=30, lifetime=30)
print(sum(len(r) for _, r in zone.iterate_rdatasets(dns.rdatatype.TXT)), zone.get_soa().serial)
`

func TestDnspythonTransfersAZone(t *testing.T) {
	t.Parallel()
	python := requireTool(t, "python3")
	node, zone, _ := startWithTransferKey(t)
	records := len(createLargeZone(t, node, zone.Id))
	script := filepath.Join(t.TempDir(), "transfer.py")
	if err := os.WriteFile(script, []byte(dnspythonTransfer), 0o600); err != nil {
		t.Fatal(err)
	}
	host, port, _ := strings.Cut(node.DNSAddresses[0], ":")
	want := fmt.Sprintf("%d %d\n", records, serial(t, node, zone.Id))
	for _, kind := range []string{"AXFR", "IXFR"} {
		if out, err := exec.CommandContext(t.Context(), python, "-I", script, host, port, testSecret(1), kind).CombinedOutput(); err != nil || string(out) != want {
			t.Errorf("%s: %v: %s, want %s", kind, err, out, want)
		}
	}
}
