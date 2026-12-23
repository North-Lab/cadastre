package wire

import (
	"strings"
	"testing"
)

func TestParseDataRefusesMistakes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		recordType   Type
		text, reason string
	}{
		{TypeA, "", "IPv4"},
		{TypeA, "2001:db8::1", "IPv4"},
		{TypeA, "192.0.2.1 192.0.2.2", "IPv4"},
		{TypeA, "192.0.2.1\n192.0.2.2", "control character"},
		{TypeA, "192.0.2.1 ; the printer", "comment"},
		{TypeAAAA, "192.0.2.1", "IPv6"},
		{TypeAAAA, "fe80::1%eth0", "no zone"},
		{TypeCNAME, "", "trailing dot"},
		{TypeCNAME, "www", "trailing dot"},
		{TypeCNAME, "@", "trailing dot"},
		{TypeCNAME, "a..example.", "trailing dot"},
		{TypeCNAME, `a\.b.example.`, "dot inside a label"},
		{TypeNS, "ns1.example. ns2.example.", "trailing dot"},
		{TypeMX, "mail.example.", "preference"},
		{TypeMX, "10 mail", "trailing dot"},
		{TypeMX, "65536 mail.example.", "preference"},
		{TypeTXT, "", "double quotes"},
		{TypeTXT, "two words", "double quotes"},
		{TypeTXT, `"open`, "double quotes"},
		{TypeTXT, "a;b", "comment"},
		{TypeTXT, `"\256"`, "above 255"},
		{TypeTXT, `"\12"`, "incomplete"},
	} {
		if _, err := ParseData(test.recordType, test.text); err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("ParseData(%d, %q): %v, want an error about %q", test.recordType, test.text, err, test.reason)
		}
	}
}

func TestParseDataDecodesEscapesInNames(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`HP\ Printer.example.`, `HP\032Printer.example.`} {
		data, err := ParseData(TypeCNAME, text)
		if err != nil || data.Target() != "HP Printer.example." {
			t.Errorf("%q points to %q, %v", text, data.Target(), err)
		}
	}
}

func TestEqualDataIgnoresSpelling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		recordType Type
		a, b       string
		equal      bool
	}{
		{TypeAAAA, "2001:db8::1", "2001:DB8:0::1", true},
		{TypeMX, "10 mail.example.", "010  MAIL.example.", true},
		{TypeMX, "10 mail.example.", "20 mail.example.", false},
		{TypeTXT, `"a"`, `"\097"`, true},
		{TypeTXT, `"a"`, `"A"`, false},
		{TypeTXT, `"a" "b"`, `"ab"`, false},
	} {
		a, errA := ParseData(test.recordType, test.a)
		b, errB := ParseData(test.recordType, test.b)
		if errA != nil || errB != nil {
			t.Fatal(errA, errB)
		}
		if a.Equal(b) != test.equal {
			t.Errorf("%q and %q equal: %v", test.a, test.b, !test.equal)
		}
	}
}
