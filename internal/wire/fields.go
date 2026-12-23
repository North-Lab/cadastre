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
		strs = append(strs, quote(text[:maxStringLength]))
		text = text[maxStringLength:]
	}
	return strings.Join(append(strs, quote(text)), " ")
}

func quote(text string) string {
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

// FormatCAA writes a CAA value, whose text is one string of any length.
func FormatCAA(flags int32, tag, value string) string {
	return fmt.Sprintf("%d %s %s", flags, tag, quote(value))
}
