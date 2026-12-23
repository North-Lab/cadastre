package wire

import (
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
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
		{TypeTXT, " ", "double quotes"},
		{TypeSRV, "0 5 sip.example.", "a weight, a port"},
		{TypeSRV, "0 5 70000 sip.example.", "a port"},
		{TypeSRV, "0 5 5060 sip", "trailing dot"},
		{TypeSRV, `0 5 5060 a\.b.example.`, "dot inside a label"},
		{TypeCAA, `0 issue`, "a tag"},
		{TypeCAA, `0 issue "ca.example`, "double quotes"},
		{Type(dns.TypeURI), `10 1 "https://a.example/`, "double quotes"},
		{Type(dns.TypeHINFO), `a "b`, "an operating system"},
		{Type(dns.TypeSSHFP), "ED25519 2 abcd", "such as 4 2"},
		{Type(dns.TypeX25), "abc", "digits"},
		{Type(dns.TypeSVCB), `1 . key1=\002h2`, "write alpn instead of key1"},
		{Type(dns.TypeSVCB), "1 . key900 key1=h2", "write alpn instead of key1"},
		{Type(dns.TypeSVCB), `1 . port=1 key3="\001\187"`, "write port instead of key3"},
		{Type(dns.TypeDELEG), "key1=192.0.2.1", "instead of key1"},
		{TypeCAA, `0 is-sue "ca.example"`, "letters and digits"},
		{TypeCAA, `256 issue "ca.example"`, "flags"},
		{TypeCAA, `0 issue ca.example extra`, "double quotes"},
		{Type(dns.TypeURI), `10 1 ""`, "a URI"},
		{Type(dns.TypeTLSA), "3 1 1 xyz", "hexadecimal"},
		{Type(dns.TypeTLSA), "3 1 1 abc", "hexadecimal"},
		{Type(dns.TypeTLSA), "3 1 1", "hexadecimal"},
		{Type(dns.TypeSSHFP), "4 2 ", "a fingerprint"},
		{Type(dns.TypeOPENPGPKEY), "A", "base64"},
		{Type(dns.TypeRP), `joe.example. a\.b.example.`, "dot inside a label"},
		{Type(dns.TypeHIP), "2 2001 AQID rvs", "rendezvous"},
		{Type(dns.TypeHIP), "2 " + strings.Repeat("00", 256) + " AQID", "longer than 255"},
		{Type(dns.TypeHINFO), `"PC Linux"`, "an operating system"},
		{Type(dns.TypeHINFO), `a b c`, "an operating system"},
		{Type(dns.TypeHINFO), `a ` + strings.Repeat("b", 256), "an operating system"},
		{Type(dns.TypeUINFO), `"a" "b"`, "one string"},
		{Type(dns.TypeNINFO), ``, "one or more strings"},
		{Type(dns.TypeNID), "10 0014:4fff:ff20:ee64zz", "four hexadecimal digits"},
		{Type(dns.TypeNID), "10 0014x4fff:ff20:ee64", "four hexadecimal digits"},
		{Type(dns.TypeGPOS), "NaN 0 0", "a longitude"},
		{Type(dns.TypeLOC), "42 21 NaN N 71 6 18 W 0m", "a latitude"},
		{Type(dns.TypeLOC), "90 0 1 N 71 6 18 W 0m", "a latitude"},
		{Type(dns.TypeLOC), "42 N 180 1 E 0m", "a longitude"},
		{Type(dns.TypeLOC), "42 N 71 W 42849673m", "the altitude"},
		{Type(dns.TypeLOC), "42 N 71 W 0m 1m 1m 1m 1m", "an altitude in metres"},
		{Type(dns.TypeLOC), "42 N 71 W 0m .", "an altitude in metres"},
		{Type(dns.TypeSVCB), "1 svc", "trailing dot"},
		{Type(dns.TypeSVCB), "0 svc.example. port=1", "an alias"},
		{Type(dns.TypeSVCB), "1 . port=1 port=2", "port is there more than once"},
		{Type(dns.TypeSVCB), "1 . mandatory=port", "not one of the others"},
		{Type(dns.TypeSVCB), "1 . mandatory=mandatory", "not one of the others"},
		{Type(dns.TypeSVCB), "1 . mandatory=port,port port=1", "each once"},
		{Type(dns.TypeSVCB), "1 . mandatory", "one or more"},
		{Type(dns.TypeSVCB), "1 . alpn", "alpn has no value"},
		{Type(dns.TypeSVCB), "1 . ech", "ech has no value"},
		{Type(dns.TypeSVCB), "1 . no-default-alpn", "needs alpn"},
		{Type(dns.TypeSVCB), "1 . port=x", "parameters"},
		{Type(dns.TypeSVCB), "1 . colour=red", "parameters"},
		{Type(dns.TypeSVCB), "1 . key65539=1", "up to 65534"},
		{Type(dns.TypeSVCB), "1 . port=1 mandatory=key65539", "up to 65534"},
		{Type(dns.TypeHTTPS), "1 . ipv6hint=fe80::1%eth0", "no zone"},
		{Type(dns.TypeDELEG), "server-name=a.example. server-name=b.example.", "server-name is there more than once"},
		{Type(dns.TypeDELEG), `server-name=a\.b.example.`, "dot inside a label"},
		{Type(dns.TypeDELEG), "server-ipv6=fe80::1%eth0", "no zone"},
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
		{TypeSRV, "0 5 5060 sip.example.", "00 5  5060 SIP.example.", true},
		{TypeCAA, `0 issue "ca.example"`, `0 ISSUE ca.example`, true},
		{TypeCAA, `0 issue "ca.example"`, `0 issue "CA.example"`, false},
		{Type(dns.TypeTLSA), "3 1 1 ABCD", "3 1 1 ( ab cd )", true},
		{Type(dns.TypeCERT), "PGP 0 0 AQID", "3 0 0 AQ ID", true},
		{Type(dns.TypeRP), `joe\.north.example. .`, `Joe\046north.example. .`, true},
		{Type(dns.TypeRP), `joe\.north.example. .`, `joe.north.example. .`, false},
		{Type(dns.TypeHIP), "2 20AB AQID A.example. b.example.", "2 20ab AQID a.example. B.example.", true},
		{Type(dns.TypeCSYNC), "1 3 A NS AAAA", "1 3 AAAA A NS NS", true},
		{Type(dns.TypeHTTPS), `1 . alpn=h2 port=443 mandatory=port,alpn`, `1 . mandatory="alpn,key3" port=443 alpn="h2"`, true},
		{Type(dns.TypeHTTPS), "1 . alpn=h2,h3", "1 . alpn=h3,h2", false},
		{Type(dns.TypeDELEG), "server-name=A.example. server-ipv4=192.0.2.1", "server-ipv4=192.0.2.1 server-name=a.example.", true},
		{TypeTXT, `"` + strings.Repeat("a", 300) + `"`, `"` + strings.Repeat("a", 255) + `" "` + strings.Repeat("a", 45) + `"`, true},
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

func TestOneStringCanBeLongerThan255Bytes(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 300)
	for recordType, text := range map[Type]string{
		TypeCAA:           FormatCAA(0, "issue", long),
		Type(dns.TypeURI): `10 1 "` + long + `"`,
	} {
		data, err := ParseData(recordType, text)
		if err != nil {
			t.Error(err)
		} else if !strings.HasSuffix(data.canonical, long) {
			t.Errorf("%s does not end with the text: %q", recordType, data.canonical)
		}
	}
}
