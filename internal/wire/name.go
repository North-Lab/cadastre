// Package wire speaks DNS: names, record data, messages and the servers that
// carry them. It is the only package that may use miekg/dns, and none of that
// library's types appear in what it exports (ADR 0001).
package wire

import (
	"errors"
	"fmt"
	"strings"
)

const (
	maxLabelLength = 63
	maxNameLength  = 255
)

// Name is a full domain name with a trailing dot. Its labels are the bytes on
// the wire, without escapes, so a label never contains a dot.
type Name string

var (
	errDotInLabel         = errors.New("a dot inside a label is not supported")
	errBackslashInMailbox = errors.New("it has a backslash")
)

// ParseName reads a full name in zone-file syntax. The trailing dot is
// optional, and a space needs no escape.
func ParseName(text string) (Name, error) {
	labels, err := parseLabels(text)
	if err != nil {
		return "", fmt.Errorf("%q is not a domain name: %w", text, err)
	}
	for _, label := range labels {
		if strings.Contains(label, ".") {
			return "", fmt.Errorf("%q is not a domain name: %w", text, errDotInLabel)
		}
	}
	return Name(strings.Join(labels, ".") + "."), nil
}

// parseLabels returns the labels of a name with their escapes decoded.
func parseLabels(text string) ([]string, error) {
	if text == "." {
		return nil, nil
	}
	if text == "" {
		return nil, errors.New("it is empty")
	}
	var labels []string
	var label []byte
	length := 1
	finish := func() error {
		if len(label) == 0 {
			return errors.New("it has an empty label")
		}
		if len(label) > maxLabelLength {
			return fmt.Errorf("a label is longer than %d bytes", maxLabelLength)
		}
		if length += 1 + len(label); length > maxNameLength {
			return fmt.Errorf("it is longer than %d bytes", maxNameLength)
		}
		labels = append(labels, string(label))
		label = label[:0]
		return nil
	}
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '.':
			if err := finish(); err != nil {
				return nil, err
			}
		case c == '\\':
			decoded, width, err := parseEscape(text[i+1:])
			if err != nil {
				return nil, err
			}
			label = append(label, decoded)
			i += width
		case c < ' ' || c == 0x7f:
			return nil, errors.New("it has a control character")
		case c > 0x7f:
			return nil, errors.New("it has a character outside ASCII; write an internationalised name in its xn-- form")
		default:
			label = append(label, c)
		}
	}
	if len(label) > 0 {
		if err := finish(); err != nil {
			return nil, err
		}
	}
	return labels, nil
}

// parseEscape decodes what follows a backslash: three digits or one character.
func parseEscape(text string) (decoded byte, width int, err error) {
	if text == "" {
		return 0, 0, errors.New("it ends in a backslash")
	}
	if text[0] < '0' || text[0] > '9' {
		return text[0], 1, nil
	}
	if len(text) < 3 {
		return 0, 0, errors.New(`it has an incomplete \DDD escape`)
	}
	value := 0
	for _, c := range []byte(text[:3]) {
		if c < '0' || c > '9' {
			return 0, 0, errors.New(`it has an incomplete \DDD escape`)
		}
		value = value*10 + int(c-'0')
	}
	if value > 255 {
		return 0, 0, fmt.Errorf(`it has the escape \%s, which is above 255`, text[:3])
	}
	return byte(value), 3, nil
}

// Key is the name in the form to compare and look up by, because DNS ignores
// the case of ASCII letters and of nothing else.
func (n Name) Key() Name {
	for i := range len(n) {
		if isUpper(n[i]) {
			key := []byte(n)
			for j := i; j < len(key); j++ {
				if isUpper(key[j]) {
					key[j] += 'a' - 'A'
				}
			}
			return Name(key)
		}
	}
	return n
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

// Parent is the name without its first label. The root has none.
func (n Name) Parent() (Name, bool) {
	if n == "." {
		return "", false
	}
	_, parent, _ := strings.Cut(string(n), ".")
	if parent == "" {
		return ".", true
	}
	return Name(parent), true
}

// LabelsBelow returns the labels that name has in front of zone, or false when
// it is neither the zone's name nor below it. Both must be Keys.
func (n Name) LabelsBelow(zone Name) ([]string, bool) {
	if n == zone {
		return nil, true
	}
	suffix := "." + string(zone)
	if zone == "." {
		suffix = "."
	}
	front, ok := strings.CutSuffix(string(n), suffix)
	if !ok {
		return nil, false
	}
	return strings.Split(front, "."), true
}

// Move puts a name that is below from at the same place below to. It returns
// false when the new name is too long.
func (n Name) Move(from, to Name) (Name, bool) {
	front := string(n)
	if from != "." {
		front = front[:len(front)-len(from)]
	}
	moved := front + string(to)
	if to == "." {
		moved = front
	}
	const rootLabel = 1
	if len(moved)+rootLabel > maxNameLength {
		return "", false
	}
	return Name(moved), true
}
