package wire

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
)

// Type is a record type, or a type that only a question can have.
type Type uint16

const (
	TypeA     = Type(dns.TypeA)
	TypeNS    = Type(dns.TypeNS)
	TypeCNAME = Type(dns.TypeCNAME)
	TypeSOA   = Type(dns.TypeSOA)
	TypeMX    = Type(dns.TypeMX)
	TypeTXT   = Type(dns.TypeTXT)
	TypeAAAA  = Type(dns.TypeAAAA)
	TypeDS    = Type(dns.TypeDS)
	TypeRRSIG = Type(dns.TypeRRSIG)
	TypeNSEC  = Type(dns.TypeNSEC)
	TypeNSEC3 = Type(dns.TypeNSEC3)
	TypeDNAME = Type(dns.TypeDNAME)
	TypeOPT   = Type(dns.TypeOPT)
	TypeIXFR  = Type(dns.TypeIXFR)
	TypeAXFR  = Type(dns.TypeAXFR)
	TypeANY   = Type(dns.TypeANY)
)

var storedTypes = map[string]Type{
	"A": TypeA, "AAAA": TypeAAAA, "CNAME": TypeCNAME, "MX": TypeMX, "NS": TypeNS, "TXT": TypeTXT,
}

// ParseType reads the name of a type that a record set can have.
func ParseType(text string) (Type, error) {
	t, ok := storedTypes[text]
	if !ok {
		return 0, fmt.Errorf("%q is not a supported record type", text)
	}
	return t, nil
}

type Data struct {
	rr     dns.RR
	target Name
	// canonical is the canonicalForm of a value that was parsed. A received one
	// has none, because it would double the memory that the cache needs.
	canonical string
}

type Record struct {
	Name Name
	TTL  uint32
	Data Data
}

// ParseData reads a value in zone-file syntax. Names in it must be full.
func ParseData(t Type, text string) (Data, error) {
	data, err := parseData(t, text)
	if err != nil {
		return Data{}, fmt.Errorf("%q is not a valid %s value: %w", text, dns.TypeToString[uint16(t)], err)
	}
	return data, nil
}

func parseData(t Type, text string) (Data, error) {
	if err := checkOneValue(text); err != nil {
		return Data{}, err
	}
	const noOrigin = ""
	parsed, err := dns.NewData(uint16(t), text, noOrigin)
	if err != nil {
		return Data{}, describeSyntaxError(t)
	}
	switch value := parsed.(type) {
	case rdata.A:
		return newData(&dns.A{A: value})
	case rdata.AAAA:
		if value.Addr.Zone() != "" {
			return Data{}, errors.New("an address in DNS has no zone")
		}
		return newData(&dns.AAAA{AAAA: value})
	case rdata.TXT:
		if len(value.Txt) == 0 {
			return Data{}, describeSyntaxError(t)
		}
		return newData(&dns.TXT{TXT: value})
	case rdata.CNAME:
		return newDataWithTarget(value.Target, func(target string) dns.RR {
			return &dns.CNAME{CNAME: rdata.CNAME{Target: target}}
		})
	case rdata.NS:
		return newDataWithTarget(value.Ns, func(target string) dns.RR {
			return &dns.NS{NS: rdata.NS{Ns: target}}
		})
	case rdata.MX:
		return newDataWithTarget(value.Mx, func(target string) dns.RR {
			return &dns.MX{MX: rdata.MX{Preference: value.Preference, Mx: target}}
		})
	}
	return Data{}, errors.New("the type is not supported")
}

func newData(rr dns.RR) (Data, error) {
	canonical, err := canonicalForm(rr)
	return Data{rr: rr, target: targetOf(rr), canonical: canonical}, err
}

func newDataWithTarget(text string, build func(target string) dns.RR) (Data, error) {
	target, err := ParseName(text)
	if err != nil {
		return Data{}, err
	}
	return newData(build(string(target)))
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

// canonicalForm is the same for every spelling of a value. RFC 4034, section
// 6.2, lists the types whose names have no case. Its rare ones are left out, so
// two spellings of one of those differ.
func canonicalForm(rr dns.RR) (string, error) {
	rr = rr.Clone()
	*rr.Header() = dns.Header{Name: "."}
	key := func(name *string) { *name = string(Name(*name).Key()) }
	switch rr := rr.(type) {
	case *dns.CNAME:
		key(&rr.Target)
	case *dns.DNAME:
		key(&rr.Target)
	case *dns.NS:
		key(&rr.Ns)
	case *dns.PTR:
		key(&rr.Ptr)
	case *dns.MX:
		key(&rr.Mx)
	case *dns.SRV:
		key(&rr.Target)
	case *dns.SOA:
		key(&rr.Ns)
		key(&rr.Mbox)
	case *dns.RRSIG:
		key(&rr.SignerName)
	}
	m := dns.Msg{Answer: []dns.RR{rr}}
	if err := m.Pack(); err != nil {
		return "", errors.New("it does not fit in a DNS message")
	}
	return string(m.Data), nil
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

func describeSyntaxError(t Type) error {
	switch t {
	case TypeA:
		return errors.New("expected an IPv4 address")
	case TypeAAAA:
		return errors.New("expected an IPv6 address")
	case TypeTXT:
		return errors.New(`expected one or more strings, each in double quotes`)
	case TypeMX:
		return errors.New("expected a preference and a full name with its trailing dot, such as 10 mail.example.com.")
	default:
		return errors.New("expected a full name with its trailing dot, such as www.example.com.")
	}
}

// Target is the name that a CNAME, DNAME, NS or MX value points to.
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
	return canonicalForm(d.rr)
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
	const header, perString, perListItem, worstCase = 100, 16, 16, 32
	size := header + 2*r.Data.rr.Len()
	switch rr := r.Data.rr.(type) {
	case *dns.A, *dns.AAAA, *dns.CNAME, *dns.DNAME, *dns.NS, *dns.PTR, *dns.MX, *dns.SOA, *dns.SRV,
		*dns.DS, *dns.DNSKEY, *dns.RRSIG, *dns.RFC3597:
		return size
	case *dns.TXT:
		size += perListItem * cap(rr.Txt)
		for _, text := range rr.Txt {
			size += perString + 2*len(text)
		}
		return size
	case *dns.NSEC:
		return size + 2*cap(rr.TypeBitMap)
	case *dns.NSEC3:
		return size + 2*cap(rr.TypeBitMap)
	default:
		return header + worstCase*rr.Len()
	}
}

func (d Data) record(owner Name, ttl uint32) dns.RR {
	rr := d.rr.Clone()
	*rr.Header() = dns.Header{Name: string(owner), TTL: ttl, Class: dns.ClassINET}
	return rr
}

// Mailbox is the address of the person in charge of a zone, written as a name
// whose first label is the part before the @.
type Mailbox struct{ escaped string }

// ParseMailbox reads a mailbox. Unlike in any other name, a dot inside a label
// is allowed, and is written \. as in a zone file.
func ParseMailbox(text string) (Mailbox, error) {
	labels, err := parseLabels(text)
	if err == nil && slices.ContainsFunc(labels, func(label string) bool { return strings.Contains(label, `\`) }) {
		err = errors.New("it has a backslash")
	}
	if err != nil {
		return Mailbox{}, fmt.Errorf("%q is not a mailbox: %w", text, err)
	}
	for i := range labels {
		labels[i] = strings.ReplaceAll(labels[i], ".", `\.`)
	}
	return Mailbox{strings.Join(labels, ".") + "."}, nil
}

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

// FitInMessage reports whether the largest DNS message can hold all records.
func FitInMessage(records []Record) bool {
	const questionAndOPT = maxNameLength + 4 + 11
	size := dns.MsgHeaderSize + questionAndOPT
	for _, r := range records {
		size += r.Data.record(r.Name, r.TTL).Len()
	}
	return size <= dns.MaxMsgSize
}

// IsForOneAnswer reports whether a question of this type asks for records that
// fit in one answer. The others are transfers and types that only have a
// meaning between two servers (RFC 6895, section 3.1).
func (t Type) IsForOneAnswer() bool {
	const firstMeta, lastMeta = 128, 255
	return t != 0 && t != TypeOPT && (t < firstMeta || t > lastMeta || t == TypeANY)
}
