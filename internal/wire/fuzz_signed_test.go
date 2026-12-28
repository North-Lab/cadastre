package wire_test

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

const fuzzKeyName = "fuzz.key."

var fuzzKey = wire.Key{ID: "k", Algorithm: wire.HMACSHA256, Secret: []byte("a secret for fuzzing")}

// fuzzedZones is a node without its log on disk, and with one key that may
// change and read everything.
type fuzzedZones struct {
	store *zones.Store
	// updates counts those that got as far as the zones.
	updates int
	err     error
}

func (*fuzzedZones) Allows(netip.Addr) bool { return true }

func (*fuzzedZones) Key(name wire.Name) (wire.Key, wire.Code) {
	if name != fuzzKeyName {
		return wire.Key{}, wire.BadKey
	}
	return fuzzKey, wire.Success
}

func (*fuzzedZones) LogRefusal(netip.Addr, wire.Name, wire.Code) {}

func (*fuzzedZones) AllowsZone(wire.Name) bool { return true }

func (*fuzzedZones) AllowsName(wire.Name) bool { return true }

func (*fuzzedZones) AllowsType(wire.Type) bool { return true }

func (z *fuzzedZones) Update(from wire.Update) wire.Code {
	ids := 0
	update, refusal := zones.NewUpdate(from, func() string { ids++; return fmt.Sprintf("new%d", ids) })
	if refusal != nil {
		return refusal.Code
	}
	z.updates++
	outcome, _, err := z.store.ApplyUpdate(owners.Owner{Kind: owners.UpdateKey, Name: "fuzz.key"}, z, update)
	if err != nil {
		// This would stop every node of a cluster.
		z.err = fmt.Errorf("an update that was accepted cannot be read: %w", err)
	}
	return outcome.Code
}

func (z *fuzzedZones) Transfer(wanted wire.Transfer) ([]wire.Record, wire.Code) {
	records, ok := z.store.Transfer(wanted.Zone)
	if !ok {
		return nil, wire.NotAuthoritative
	}
	return records, wire.Success
}

func newFuzzedZones(t *testing.T) *fuzzedZones {
	t.Helper()
	owner := owners.Owner{Kind: owners.UpdateKey, Name: "fuzz.key"}
	soa := zones.SOA{PrimaryServer: "ns.home.example", Mailbox: "nobody.invalid", TTL: 60, NegativeTTL: 60}
	set := func(id, name, recordType string, values ...string) zones.RecordSet {
		return zones.RecordSet{ID: id, ZoneID: "z", Name: name, Type: recordType, TTL: 60, Values: values, Owner: owner}
	}
	withReverse := set("1", "www.home.example", "A", "192.0.2.1", "192.0.2.2")
	withReverse.ReverseRecords = true
	z := &fuzzedZones{store: zones.NewStore()}
	restoreInto(t, z.store, zones.Snapshot{
		{Zone: zones.Zone{ID: "r", Name: "2.0.192.in-addr.arpa", SOA: soa, Serial: 1}},
		{Zone: zones.Zone{ID: "z", Name: "home.example", SOA: soa, Serial: 5}, RecordSets: []zones.RecordSet{
			withReverse,
			set("2", "home.example", "NS", "ns.home.example."),
			set("3", "*.home.example", "CNAME", "www.home.example."),
			set("4", "text.home.example", "TXT", `"one" "two"`),
			set("5", "moved.home.example", "DNAME", "elsewhere.example."),
			set("6", "a.b.home.example", "HTTPS", `1 . alpn="h2"`),
		}},
	})
	return z
}

func restoreInto(t *testing.T, store *zones.Store, snapshot zones.Snapshot) {
	t.Helper()
	replace, err := store.PrepareRestore(snapshot, nil)
	if err != nil {
		t.Fatalf("the zones cannot be restored: %v", err)
	}
	replace()
}

func sameRecord(a, b wire.Record) bool {
	return a.Name.Key() == b.Name.Key() && a.TTL == b.TTL && a.Data.Type() == b.Data.Type() && a.Data.Equal(b.Data)
}

// send signs a message and returns what a client reads from the replies.
func (z *fuzzedZones) send(t *testing.T, packet []byte) (reply wire.Reply, accepted bool) {
	t.Helper()
	signed := wire.SignForTest(packet, fuzzKeyName, fuzzKey)
	replies, err := wire.Respond(wire.Handlers{Query: noQueries, Updates: z, Transfers: z}, signed)
	if err != nil || z.err != nil {
		t.Fatal(err, z.err)
	}
	if replies == nil {
		return wire.Reply{}, false
	}
	reply, err = wire.ReadReplies(signed, replies, fuzzKey)
	if err != nil {
		t.Fatal(err)
	}
	return reply, true
}

func noQueries(wire.Query) wire.Response { return wire.Response{Code: wire.Refused} }

// requireTransfer checks that a client gets just what the zone holds.
func (z *fuzzedZones) requireTransfer(t *testing.T, zone string) {
	t.Helper()
	reply, _ := z.send(t, fuzzMessage(0, 1, 0, 0, fuzzQuestion(zone, 252)))
	want, ok := z.store.Transfer(wire.Name(zone))
	if !ok || reply.Code != wire.Success || !reply.IsSigned || !slices.EqualFunc(reply.Answer, want, sameRecord) {
		t.Fatalf("the transfer of %s is %s, signed %v, with %+v; want %+v", zone, reply.Code, reply.IsSigned, reply.Answer, want)
	}
}

// holds reports whether the records are one whole zone, or its SOA record alone.
func (z *fuzzedZones) holds(records []wire.Record) bool {
	return slices.ContainsFunc(z.store.Zones(), func(zone zones.Zone) bool {
		whole, ok := z.store.Transfer(wire.Name(zone.Name + "."))
		return ok && (slices.EqualFunc(records, whole, sameRecord) || slices.EqualFunc(records, whole[:1], sameRecord))
	})
}

func fuzzName(name string) []byte {
	var b []byte
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		b = append(append(b, byte(len(label))), label...)
	}
	return append(b, 0)
}

func fuzzQuestion(name string, recordType uint16) []byte {
	return append(binary.BigEndian.AppendUint16(fuzzName(name), recordType), 0, 1)
}

func fuzzRecord(name string, recordType, class uint16, ttl uint32, data ...byte) []byte {
	b := binary.BigEndian.AppendUint16(fuzzName(name), recordType)
	b = binary.BigEndian.AppendUint16(b, class)
	b = binary.BigEndian.AppendUint32(b, ttl)
	b = binary.BigEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...)
}

func fuzzMessage(opcode byte, questions, answers, authorities uint16, parts ...[]byte) []byte {
	b := []byte{0x12, 0x34, opcode << 3, 0}
	for _, n := range []uint16{questions, answers, authorities, 0} {
		b = binary.BigEndian.AppendUint16(b, n)
	}
	return append(b, slices.Concat(parts...)...)
}

// FuzzSignedMessage gives DNS updates and requests for zone transfers a good
// signature, and follows them to what they change or send. Without the signature,
// a fuzzer would get no further than the check of it.
func FuzzSignedMessage(f *testing.F) {
	const (
		update    = 5
		internet  = 1
		none      = 254
		anything  = 255
		homeZone  = "home.example"
		typeA     = 1
		typeCNAME = 5
		typeSOA   = 6
		typeMX    = 15
		typeTXT   = 16
		typeSRV   = 33
		typeNAPTR = 35
		typeDNAME = 39
		typeHTTPS = 65
		typeCAA   = 257
	)
	zone := fuzzQuestion(homeZone, typeSOA)
	soaData := append(append(fuzzName("ns.home.example"), fuzzName("nobody.invalid")...), make([]byte, 20)...)
	for _, step := range [][]byte{
		fuzzRecord("new.home.example", typeA, internet, 300, 192, 0, 2, 3),
		fuzzRecord("www.home.example", typeA, none, 0, 192, 0, 2, 1),
		fuzzRecord("www.home.example", typeA, anything, 0),
		fuzzRecord("www.home.example", anything, anything, 0),
		fuzzRecord("home.example", typeSOA, internet, 0, soaData...),
		fuzzRecord("text.home.example", typeTXT, internet, 300, 3, '"', '\\', 0xFF, 0),
		fuzzRecord("alias.home.example", typeCNAME, internet, 300, fuzzName("WWW.home.example")...),
		fuzzRecord("home.example", typeMX, internet, 300, append([]byte{0, 10}, fuzzName("mail.home.example")...)...),
		fuzzRecord("_x._tcp.home.example", typeSRV, internet, 300, append([]byte{0, 1, 0, 2, 0, 80}, fuzzName("www.home.example")...)...),
		fuzzRecord("n.home.example", typeNAPTR, internet, 300, append([]byte{0, 1, 0, 2, 1, 'u', 3, 'E', '2', 'U', 2, '!', '!'}, 0)...),
		fuzzRecord("b.home.example", typeDNAME, internet, 300, fuzzName("elsewhere.example")...),
		fuzzRecord("web.home.example", typeHTTPS, internet, 300, 0, 1, 0, 0, 1, 0, 3, 2, 'h', '2', 0, 4, 0, 4, 192, 0, 2, 1),
		fuzzRecord("home.example", typeCAA, internet, 300, append([]byte{0, 5}, "issueca.example"...)...),
		fuzzRecord("new.home.example", 65400, internet, 300, 1, 2, 3),
		fuzzRecord("1.home.example", typeA, internet, 1<<31, 192, 0, 2, 1),
	} {
		f.Add(fuzzMessage(update, 1, 0, 1, zone, step))
		f.Add(fuzzMessage(update, 1, 1, 1, zone, fuzzRecord("home.example", anything, anything, 0), step))
	}
	for _, prerequisite := range [][]byte{
		fuzzRecord("www.home.example", anything, none, 0),
		fuzzRecord("www.home.example", typeA, none, 0),
		fuzzRecord("www.home.example", typeA, anything, 0),
		fuzzRecord("www.home.example", typeA, internet, 0, 192, 0, 2, 1),
		fuzzRecord("home.example", typeSOA, internet, 0, soaData...),
	} {
		f.Add(fuzzMessage(update, 1, 1, 0, zone, prerequisite))
	}
	f.Add(fuzzMessage(update, 1, 0, 1, fuzzQuestion("2.0.192.in-addr.arpa", typeSOA), fuzzRecord("1.2.0.192.in-addr.arpa", 12, internet, 60, fuzzName("x.home.example")...)))
	f.Add(fuzzMessage(0, 1, 0, 0, fuzzQuestion(homeZone, 252)))
	f.Add(fuzzMessage(0, 1, 0, 1, fuzzQuestion(homeZone, 251), fuzzRecord(homeZone, typeSOA, internet, 0, soaData...)))
	f.Add(fuzzMessage(0, 1, 0, 0, fuzzQuestion("absent.example", 252)))

	f.Fuzz(func(t *testing.T, packet []byte) {
		fuzztest.EndIfHung(t)
		const headerSize, tooLong = 12, 60000
		if len(packet) < headerSize || len(packet) > tooLong {
			return
		}
		z := newFuzzedZones(t)
		before, serial := z.store.Snapshot(), z.store.Zones()
		reply, accepted := z.send(t, packet)
		if !accepted {
			return
		}
		if z.updates == 0 || reply.Code != wire.Success {
			if after := z.store.Snapshot(); !reflect.DeepEqual(after, before) || !reflect.DeepEqual(z.store.Zones(), serial) {
				t.Fatalf("a message that was answered with %s changed the zones to %+v", reply.Code, after)
			}
			if reply.Code == wire.Success && (!reply.IsSigned || !z.holds(reply.Answer)) {
				t.Fatalf("a transfer is signed %v, with what no zone holds: %+v", reply.IsSigned, reply.Answer)
			}
			return
		}
		restored := zones.NewStore()
		restoreInto(t, restored, z.store.Snapshot())
		for _, zone := range z.store.Zones() {
			got, err := z.store.RecordSets(zone.ID)
			again, errAgain := restored.RecordSets(zone.ID)
			if err != nil || errAgain != nil || !reflect.DeepEqual(got, again) {
				t.Fatalf("%s holds %+v, and after a restart %+v", zone.Name, got, again)
			}
			z.requireTransfer(t, zone.Name+".")
		}
	})
}

// FuzzSignature is about messages whose signature may be anything. None of them
// can have a good one, so none may change or send something.
func FuzzSignature(f *testing.F) {
	otherKey := fuzzKey
	otherKey.Secret = []byte("another secret")
	for _, packet := range [][]byte{
		fuzzMessage(5, 1, 0, 1, fuzzQuestion("home.example", 6), fuzzRecord("www.home.example", 255, 255, 0)),
		fuzzMessage(0, 1, 0, 0, fuzzQuestion("home.example", 252)),
	} {
		f.Add(packet)
		f.Add(wire.SignForTest(packet, fuzzKeyName, otherKey))
		f.Add(wire.SignForTest(packet, "unknown.", fuzzKey))
		f.Add(append(wire.SignForTest(packet, fuzzKeyName, otherKey), fuzzRecord("after.example", 1, 1, 0, 1, 2, 3, 4)...))
	}
	f.Fuzz(func(t *testing.T, packet []byte) {
		fuzztest.EndIfHung(t)
		z := newFuzzedZones(t)
		before := z.store.Snapshot()
		replies, err := wire.Respond(wire.Handlers{Query: noQueries, Updates: z, Transfers: z}, packet)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := wire.ReadReplies(packet, replies, fuzzKey)
		if err != nil {
			t.Fatal(err)
		}
		if len(replies) > 0 && reply.Code == wire.Success || z.updates > 0 || !reflect.DeepEqual(z.store.Snapshot(), before) {
			t.Fatalf("a message without a good signature had an effect, and %d replies: %x", len(replies), replies)
		}
	})
}
