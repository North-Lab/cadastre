package wire

import (
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
	"codeberg.org/miekg/dns/svcb"
)

const maxStringLength = 255

// FormatText writes any text as a TXT value in zone-file syntax. A string in
// DNS has at most 255 bytes, so a longer text becomes several.
func FormatText(text string) string {
	var strs []string
	for len(text) > maxStringLength {
		strs = append(strs, Quote(text[:maxStringLength]))
		text = text[maxStringLength:]
	}
	return strings.Join(append(strs, Quote(text)), " ")
}

// Quote writes any text as one string in zone-file syntax.
func Quote(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range []byte(text) {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < ' ' || c > '~':
			fmt.Fprintf(&b, `\%03d`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// FormatName writes a name so that it is one word in zone-file syntax. A text
// that is not a full name stays as it is, for ParseData to refuse.
func FormatName(text string) string {
	name, err := ParseName(text)
	if err != nil || !strings.HasSuffix(text, ".") {
		return text
	}
	return name.ZoneFileText()
}

// ZoneFileText writes the name as one word in zone-file syntax, which ParseName
// reads back.
func (n Name) ZoneFileText() string {
	var b strings.Builder
	for _, c := range []byte(n) {
		if c <= ' ' || c > '~' || strings.IndexByte(`"\();@$`, c) >= 0 {
			fmt.Fprintf(&b, `\%03d`, c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// LogValue is needed because a log in JSON leaves some control characters as they
// are, and writes the same sign for all bytes that are not UTF-8.
func (n Name) LogValue() slog.Value { return slog.StringValue(n.ZoneFileText()) }

// Text joins the strings of a TXT value.
func (d Data) Text() string {
	var b strings.Builder
	for _, s := range d.rr.(*dns.TXT).Txt {
		b.WriteString(unescape(s))
	}
	return b.String()
}

func (d Data) MX() (preference uint16, exchange Name) {
	return d.rr.(*dns.MX).Preference, d.target
}

func (d Data) SRV() (priority, weight, port uint16, target Name) {
	rr := d.rr.(*dns.SRV)
	return rr.Priority, rr.Weight, rr.Port, d.target
}

func (d Data) CAA() (flags uint8, tag, value string) {
	rr := d.rr.(*dns.CAA)
	return rr.Flag, rr.Tag, rr.Value
}

// Format writes a value in zone-file syntax. It fails for a value that
// ParseData would refuse or read as another one.
func (d Data) Format() (string, error) {
	text := textOf(withEscapedNames(d.rr))
	read, err := ParseData(d.Type(), text)
	if err != nil {
		return "", err
	}
	if !read.Equal(d) {
		return "", fmt.Errorf("a received %s value cannot be written in zone-file syntax", d.Type())
	}
	return text, nil
}

// withEscapedNames returns a copy for the library to write, because it writes the
// bytes of a name as they are.
func withEscapedNames(rr dns.RR) dns.RR {
	rr = rr.Clone()
	eachName(rr, func(text string, isMailbox bool) (string, error) {
		if isMailbox {
			return mailboxText(text), nil
		}
		return Name(text).ZoneFileText(), nil
	})
	return rr
}

// mailboxText takes a mailbox from the library, which has escaped the dots. It
// has no other backslash.
func mailboxText(escaped string) string {
	parts := strings.Split(escaped, `\.`)
	for i, part := range parts {
		parts[i] = Name(part).ZoneFileText()
	}
	return strings.Join(parts, `\.`)
}

// Canonical writes a value so that two of one type have the same text if they
// mean the same. One that Format cannot write is in the form for unknown types
// (RFC 3597, section 5).
func (d Data) Canonical() string {
	canonical := canonicalForm(d.Type(), d.rr)
	if d.Type().IsStored() {
		if text, err := (Data{rr: canonical}).Format(); err == nil && text != "" {
			return text
		}
	}
	message, err := pack(canonical)
	if err != nil {
		// The library reads some values that end too early, but does not pack them.
		return malformedText(canonical)
	}
	data := dataIn(message)
	return strings.TrimSpace(fmt.Sprintf(`\# %d %x`, len(data), data))
}

// dataIn returns the data of the record in a message from pack.
func dataIn(message string) string {
	const rootAndFields = 1 + 10
	return message[dns.MsgPrefixSize+dns.MsgHeaderSize+rootAndFields:]
}

func malformedText(rr dns.RR) string {
	if opt, ok := rr.(*dns.OPT); ok {
		return `\# (malformed ` + optionsText(opt) + ")"
	}
	rr = withEscapedNames(rr)
	// A DELEG has its names in one list, with a comma between them.
	eachName(rr, func(text string, _ bool) (string, error) { return strings.ReplaceAll(text, ",", `\044`), nil })
	markEmptyALPN(rr)
	return `\# (` + strings.TrimSpace("malformed "+textOf(rr)) + ")"
}

// optionsText writes each option by itself, because the library has no text for an
// OPT record. It reads a client subnet of address family 0, but does not pack it.
func optionsText(opt *dns.OPT) string {
	var texts []string
	for _, option := range opt.Options {
		alone := &dns.OPT{Options: []dns.EDNS0{option}}
		if message, err := pack(alone); err == nil {
			texts = append(texts, fmt.Sprintf("%x", dataIn(message)))
		} else {
			texts = append(texts, Quote(option.String()))
		}
	}
	return strings.Join(texts, " ")
}

// alpnOfOneEmptyID is not valid, but a server can send it. The library writes it
// like an alpn without any ID.
type alpnOfOneEmptyID struct{ *svcb.ALPN }

func (alpnOfOneEmptyID) Type() uint16 { return svcb.KeyAlpn }

func (alpnOfOneEmptyID) String() string { return `""` }

func markEmptyALPN(rr dns.RR) {
	service := serviceOf(rr)
	if service == nil {
		return
	}
	for i, parameter := range service.Value {
		if alpn, ok := parameter.(*svcb.ALPN); ok && slices.Equal(alpn.Alpn, []string{""}) {
			service.Value[i] = alpnOfOneEmptyID{alpn}
		}
	}
}

// Hints returns the addresses that the parameters of an HTTPS or SVCB value have.
func (d Data) Hints() []netip.Addr {
	var hints []netip.Addr
	if service := serviceOf(d.rr); service != nil {
		for _, parameter := range service.Value {
			switch parameter := parameter.(type) {
			case *svcb.IPV4HINT:
				hints = append(hints, parameter.Hint...)
			case *svcb.IPV6HINT:
				hints = append(hints, parameter.Hint...)
			}
		}
	}
	return hints
}

// WithoutChangingParameters leaves out what a content network changes all the time
// in an HTTPS or SVCB value: the keys for an encrypted hello, and the hints except
// those to keep. Other values stay as they are.
func (d Data) WithoutChangingParameters(keepHint func(netip.Addr) bool) Data {
	rr := d.rr.Clone()
	service := serviceOf(rr)
	if service == nil {
		return d
	}
	withoutChanging := func(hints []netip.Addr) []netip.Addr {
		return slices.DeleteFunc(hints, func(hint netip.Addr) bool { return !keepHint(hint) })
	}
	var kept []svcb.Pair
	for _, parameter := range service.Value {
		switch hints := parameter.(type) {
		case *svcb.ECHCONFIG:
			continue
		case *svcb.IPV4HINT:
			if hints.Hint = withoutChanging(hints.Hint); len(hints.Hint) == 0 {
				continue
			}
		case *svcb.IPV6HINT:
			if hints.Hint = withoutChanging(hints.Hint); len(hints.Hint) == 0 {
				continue
			}
		}
		kept = append(kept, parameter)
	}
	service.Value = kept
	return Data{rr: rr, target: d.target}
}

func serviceOf(rr dns.RR) *rdata.SVCB {
	switch rr := rr.(type) {
	case *dns.HTTPS:
		return &rr.SVCB.SVCB
	case *dns.SVCB:
		return &rr.SVCB
	}
	return nil
}

// textOf writes the strings that readCAA and readURI unescape by itself, because
// the library would write them without escapes.
func textOf(rr dns.RR) string {
	switch rr := rr.(type) {
	case *dns.CAA:
		return fmt.Sprintf("%d %s %s", rr.Flag, rr.Tag, Quote(rr.Value))
	case *dns.URI:
		return fmt.Sprintf("%d %d %s", rr.Priority, rr.Weight, Quote(rr.Target))
	default:
		return rr.Data().String()
	}
}
