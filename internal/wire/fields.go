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
	return name.Format()
}

// Format writes the name in zone-file syntax, which ParseName reads back.
func (n Name) Format() string { return escapeName(string(n)) }

func escapeName(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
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
			return escapeName(text), nil
		}
		// The library has already escaped the dots, and a mailbox has no other backslash.
		return strings.ReplaceAll(escapeName(strings.ReplaceAll(text, `\.`, "\x00")), `\000`, `\.`), nil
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
