package wire

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
)

type Data struct {
	rr     dns.RR
	target Name
	// canonical is the canonical form of a value that was parsed. A received one
	// has none, because it would double the memory that the cache needs.
	canonical string
}

type Record struct {
	Name Name
	TTL  uint32
	Data Data
}

// Must returns a value that is known to be valid, such as a parsed constant. It
// panics on an error.
func Must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// checkOneValue refuses what the library's zone-file parser drops in silence:
// comments, and anything after the first line.
func checkOneValue(text string) error {
	quoted := false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c < ' ' || c == 0x7f:
			return errors.New(`it has a control character; write it as \DDD in quotes`)
		case c == '\\':
			_, width, err := parseEscape(text[i+1:])
			if err != nil {
				return err
			}
			i += width
		case c == '"':
			quoted = !quoted
		case c == ';' && !quoted:
			return errors.New("a semicolon outside quotes starts a comment")
		}
	}
	return nil
}

func targetOf(rr dns.RR) Name {
	switch rr := rr.(type) {
	case *dns.CNAME:
		return Name(rr.Target)
	case *dns.DNAME:
		return Name(rr.Target)
	case *dns.NS:
		return Name(rr.Ns)
	case *dns.MX:
		return Name(rr.Mx)
	}
	return ""
}

// Target is the first name in a value, such as the one that a CNAME points to.
// Received data has it only for a CNAME, DNAME, NS or MX.
func (d Data) Target() Name { return d.target }

// Equal reports whether two values of one type mean the same.
func (d Data) Equal(other Data) bool {
	a, errA := d.canonicalForm()
	b, errB := other.canonicalForm()
	return errA == nil && errB == nil && a == b
}

func (d Data) canonicalForm() (string, error) {
	if d.canonical != "" {
		return d.canonical, nil
	}
	return pack(canonicalForm(d.Type(), d.rr))
}

// Type is the type of the record that has this data.
func (d Data) Type() Type { return questionType(d.rr) }

// Signature returns what an RRSIG covers and who signed it.
func (d Data) Signature() (covered Type, signer Name, ok bool) {
	signature, ok := d.rr.(*dns.RRSIG)
	if !ok {
		return 0, "", false
	}
	return Type(signature.TypeCovered), Name(signature.SignerName), true
}

// NegativeTTL is how long the zone of an SOA lets others remember that a name
// or type does not exist.
func (d Data) NegativeTTL() (seconds uint32, ok bool) {
	soa, ok := d.rr.(*dns.SOA)
	if !ok {
		return 0, false
	}
	return soa.Minttl, true
}

// MemorySize is about how many bytes the record's data takes in memory, and
// never much less. A list can take far more there than in a message: an empty
// TXT string is one byte in one and sixteen in the other.
func (r Record) MemorySize() int {
	const header = 100
	switch rr := r.Data.rr.(type) {
	case *dns.A, *dns.AAAA, *dns.CNAME, *dns.DNAME, *dns.NS, *dns.PTR, *dns.MX, *dns.SOA, *dns.SRV,
		*dns.DS, *dns.DNSKEY, *dns.RRSIG, *dns.RFC3597:
		return header + 2*rr.Len()
	default:
		return header + memoryIn(reflect.ValueOf(rr))
	}
}

// memoryIn is what a value takes apart from its own fixed size. It is too slow for
// the types that most answers have.
func memoryIn(v reflect.Value) int {
	const rounding = 16
	switch v.Kind() {
	case reflect.String:
		if strings.Contains(v.String(), `\`) {
			// The library leaves as much spare room behind a text that it had to escape.
			return 2*v.Len() + rounding
		}
		return v.Len() + rounding
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return int(v.Elem().Type().Size()) + rounding + memoryIn(v.Elem())
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[netip.Addr]() {
			// It points to a zone, which the whole process shares.
			return 0
		}
		size := 0
		for i := range v.NumField() {
			size += memoryIn(v.Field(i))
		}
		return size
	case reflect.Slice:
		size := v.Cap()*int(v.Type().Elem().Size()) + rounding
		switch v.Type().Elem().Kind() {
		case reflect.String, reflect.Interface, reflect.Slice, reflect.Struct, reflect.Pointer:
			for i := range v.Len() {
				size += memoryIn(v.Index(i))
			}
		}
		return size
	default:
		return 0
	}
}

func (d Data) record(owner Name, ttl uint32) dns.RR {
	rr := d.rr.Clone()
	*rr.Header() = dns.Header{Name: string(owner), TTL: ttl, Class: dns.ClassINET}
	return rr
}

// Mailbox is an address for mail, such as that of the person in charge of a zone,
// written as a name whose first label is the part before the @.
type Mailbox struct{ escaped string }

// ParseMailbox reads a mailbox. Unlike in any other name, a dot inside a label
// is allowed, and is written \. as in a zone file.
func ParseMailbox(text string) (Mailbox, error) {
	labels, err := parseLabels(text)
	if err == nil && slices.ContainsFunc(labels, func(label string) bool { return strings.Contains(label, `\`) }) {
		err = errBackslashInMailbox
	}
	if err != nil {
		return Mailbox{}, fmt.Errorf("%q is not a mailbox: %w", text, err)
	}
	for i := range labels {
		labels[i] = strings.ReplaceAll(labels[i], ".", `\.`)
	}
	return Mailbox{strings.Join(labels, ".") + "."}, nil
}

// ZoneFileText writes the mailbox as one word in zone-file syntax.
func (m Mailbox) ZoneFileText() string { return mailboxText(m.escaped) }

type SOA struct {
	PrimaryServer                               Name
	Mailbox                                     Mailbox
	Serial, Refresh, Retry, Expire, NegativeTTL uint32
}

func (s SOA) Data() Data {
	return Data{rr: &dns.SOA{SOA: rdata.SOA{
		Ns: string(s.PrimaryServer), Mbox: s.Mailbox.escaped,
		Serial: s.Serial, Refresh: s.Refresh, Retry: s.Retry, Expire: s.Expire, Minttl: s.NegativeTTL,
	}}}
}

// SOA returns the fields of an SOA.
func (d Data) SOA() (SOA, bool) {
	rr, ok := d.rr.(*dns.SOA)
	if !ok {
		return SOA{}, false
	}
	return SOA{Name(rr.Ns), Mailbox{rr.Mbox}, rr.Serial, rr.Refresh, rr.Retry, rr.Expire, rr.Minttl}, true
}

// FitInMessage reports whether the largest DNS message can hold all records.
func FitInMessage(records []Record) bool {
	const questionAndOPT = maxNameLength + 4 + 11
	size := dns.MsgHeaderSize + questionAndOPT
	for _, r := range records {
		size += r.size()
	}
	return size <= dns.MaxMsgSize
}

// size is what the record takes in a message without compression.
func (r Record) size() int { return r.Data.record(r.Name, r.TTL).Len() }

// Alias is the data of a CNAME that points to the target.
func Alias(target Name) Data {
	return Data{rr: &dns.CNAME{CNAME: rdata.CNAME{Target: string(target)}}, target: target}
}
