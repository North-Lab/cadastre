package wire

import (
	"fmt"
	"strings"

	"codeberg.org/miekg/dns"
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
	rr := d.rr.Clone()
	eachName(rr, func(text string, isMailbox bool) (string, error) {
		if !isMailbox {
			return Name(text).ZoneFileText(), nil
		}
		return mailboxText(text), nil
	})
	text := textOf(rr)
	read, err := ParseData(d.Type(), text)
	if err != nil {
		return "", err
	}
	if !read.Equal(d) {
		return "", fmt.Errorf("a received %s value cannot be written in zone-file syntax", d.Type())
	}
	return text, nil
}

// mailboxText takes a mailbox from the library, which has escaped the dots. It
// has no other backslash.
func mailboxText(escaped string) string {
	return strings.ReplaceAll(Name(strings.ReplaceAll(escaped, `\.`, "\x00")).ZoneFileText(), `\000`, `\.`)
}

// Canonical writes a value so that two of one type have the same text if they
// mean the same. One that Format cannot write is in the form for unknown types
// (RFC 3597, section 5).
func (d Data) Canonical() string {
	canonical := canonicalForm(d.Type(), d.rr)
	if d.Type().IsStored() {
		if text, err := (Data{rr: canonical}).Format(); err == nil {
			return text
		}
	}
	message, err := pack(canonical)
	if err != nil {
		return canonical.Data().String()
	}
	const rootAndFields = 1 + 10
	data := message[dns.MsgPrefixSize+dns.MsgHeaderSize+rootAndFields:]
	return fmt.Sprintf(`\# %d %x`, len(data), data)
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
