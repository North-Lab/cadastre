package wire

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
)

type Data struct {
	rr     dns.RR
	target Name
	// canonical is the same for every spelling of a value.
	canonical string
}

type Record struct {
	Name Name
	TTL  uint32
	Data Data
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

// Target is the first name in a value, such as the one that a CNAME points to.
func (d Data) Target() Name { return d.target }

// Equal reports whether two values of one type mean the same.
func (d Data) Equal(other Data) bool { return d.canonical == other.canonical }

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

// Alias is the data of a CNAME that points to the target.
func Alias(target Name) Data {
	return Data{rr: &dns.CNAME{CNAME: rdata.CNAME{Target: string(target)}}, target: target}
}
