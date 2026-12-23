package wire

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

// readings says how a text can come from the bytes of a message.
type readings struct{ asOneName, asAnother bool }

// readEverywhere reads a name at every offset, whatever is there. So it does not
// need to know, and cannot get wrong, where the records of each type have names.
func readEverywhere(message []byte) (names, mailboxes map[string]readings) {
	names, mailboxes = map[string]readings{}, map[string]readings{}
	note := func(in map[string]readings, text string, isAnother bool) {
		r := in[text]
		r.asOneName = r.asOneName || !isAnother
		r.asAnother = r.asAnother || isAnother
		in[text] = r
	}
	for offset := range message {
		labels, ok := labelsAt(message, offset)
		if !ok {
			continue
		}
		joined := strings.Join(labels, "")
		note(names, strings.Join(labels, ".")+".", strings.Contains(joined, "."))
		for i := range labels {
			labels[i] = strings.ReplaceAll(labels[i], ".", `\.`)
		}
		note(mailboxes, strings.Join(labels, ".")+".", strings.Contains(joined, `\`))
	}
	return names, mailboxes
}

func labelsAt(message []byte, offset int) (labels []string, ok bool) {
	for steps := 0; steps < 2*maxNameLength && offset < len(message); steps++ {
		size := int(message[offset])
		switch {
		case size == 0:
			return labels, true
		case size < 64 && offset+1+size <= len(message):
			labels = append(labels, string(message[offset+1:offset+1+size]))
			offset += 1 + size
		case size >= 192 && offset+1 < len(message):
			offset = (size-192)*256 + int(message[offset+1])
		default:
			return nil, false
		}
	}
	return nil, false
}

// decodedNames returns every name that the library takes from a message, also from
// the part before a mistake.
func decodedNames(message []byte) (names, mailboxes []string) {
	m := &dns.Msg{Data: append(make([]byte, dns.MsgPrefixSize), message...)}
	m.Unpack()
	for rr := range m.All() {
		if rr == nil {
			continue
		}
		if _, isOption := rr.(dns.EDNS0); !isOption {
			names = append(names, rr.Header().Name)
		}
		eachName(rr, func(text string, isMailbox bool) (string, error) {
			if isMailbox {
				mailboxes = append(mailboxes, text)
			} else {
				names = append(names, text)
			}
			return text, nil
		})
	}
	return names, mailboxes
}

// The fuzzer compares only the names that decodedNames returns.
func TestDecodedNamesHasTheNameOfEveryPlace(t *testing.T) {
	t.Parallel()
	const name, mailbox = "www.example.com.", `joe\.north.example.`
	for place, build := range placesOfNames() {
		packet := build(raw("www", "example", "com"))
		names, _ := decodedNames(packet)
		// The library keeps the data of a type that it does not know as bytes, without a name.
		if unknown := place == "IPSECKEY" || place == "AMTRELAY"; unknown == slices.Contains(names, name) {
			t.Errorf("%s: the names are %q", place, names)
		}
	}
	for place, build := range placesOfMailboxes() {
		if _, mailboxes := decodedNames(message(0, 1, build(raw("joe.north", "example")))); !slices.Contains(mailboxes, mailbox) {
			t.Errorf("%s: the mailboxes are %q", place, mailboxes)
		}
	}
}

func FuzzDotInsideALabel(f *testing.F) {
	for _, m := range MessagesOfTests() {
		f.Add(m)
	}
	for _, m := range everyTypeWithADot() {
		f.Add(m)
	}
	for _, data := range fuzztest.RecordData() {
		f.Add(message(0, 1, rawRecord(data.Type, data.Data)))
	}
	f.Fuzz(func(t *testing.T, message []byte) {
		fuzztest.EndIfHung(t)
		if checkNames(message) != nil {
			return
		}
		names, mailboxes := decodedNames(message)
		asNames, asMailboxes := readEverywhere(message)
		check := func(texts []string, all map[string]readings, what string) {
			for _, text := range texts {
				r, isThere := all[text]
				switch {
				case text == "": // The record has no data, as in an update.
				case !isThere:
					t.Errorf("%q is decoded, and is nowhere in the message\n%x", text, message)
				case r.asAnother && !r.asOneName:
					t.Errorf("%q gets past the check, and comes from %s\n%x", text, what, message)
				}
			}
		}
		check(names, asNames, "a label with a dot")
		check(mailboxes, asMailboxes, "a mailbox with a backslash")
	})
}

// everyTypeWithADot has a value of each type, with a dot or a backslash in the first
// label of each name, and the same value without those.
func everyTypeWithADot() (messages [][]byte) {
	for _, recordType := range StoredTypes() {
		data, err := ParseData(recordType, storedTypes[recordType].example)
		if err != nil {
			panic(err)
		}
		eachName(data.rr, func(string, bool) (string, error) { return "with-dot.example.", nil })
		m := dns.Msg{Answer: []dns.RR{data.record("owner.", 60)}}
		if err := m.Pack(); err != nil {
			panic(err)
		}
		packet := m.Data[dns.MsgPrefixSize:]
		for _, c := range []string{"-", ".", `\`} {
			messages = append(messages, bytes.ReplaceAll(packet, []byte("with-dot"), []byte("with"+c+"dot")))
		}
	}
	return messages
}
