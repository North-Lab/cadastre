package wire

import (
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
)

// An upgrade of the library can bring a type that nobody has looked at yet.
func TestEveryTypeOfTheLibraryIsStoredOrRefusedWithAReason(t *testing.T) {
	t.Parallel()
	for number, name := range dns.TypeToString {
		if number == dns.TypeNone || number == dns.TypeReserved {
			continue
		}
		got, err := ParseType(name)
		_, refused := refusedTypes[number]
		switch {
		case refused && (err == nil || !strings.Contains(err.Error(), ": ")):
			t.Errorf("%s: %v, want a refusal with its reason", name, err)
		case !refused && (err != nil || got != Type(number)):
			t.Errorf("%s: type %d, %v", name, got, err)
		}
	}
}

func TestTheExampleForEachTypeIsValid(t *testing.T) {
	t.Parallel()
	for number, expected := range storedTypes {
		_, example, ok := strings.Cut(expected, "such as ")
		if !ok {
			continue
		}
		if _, err := ParseData(Type(number), example); err != nil {
			t.Error(err)
		}
	}
}

func TestParseTypeRefusesOtherNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "a", "BOGUS", "TYPE1", "TYPE65280"} {
		if _, err := ParseType(name); err == nil || !strings.Contains(err.Error(), "not a supported record type") {
			t.Errorf("%q: %v", name, err)
		}
	}
}
