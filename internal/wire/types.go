package wire

import (
	"fmt"
	"strconv"
	"strings"

	"codeberg.org/miekg/dns"
)

// Type is a record type, or a type that only a question can have.
type Type uint16

const (
	TypeA     = Type(dns.TypeA)
	TypeNS    = Type(dns.TypeNS)
	TypeCNAME = Type(dns.TypeCNAME)
	TypePTR   = Type(dns.TypePTR)
	TypeSOA   = Type(dns.TypeSOA)
	TypeMX    = Type(dns.TypeMX)
	TypeTXT   = Type(dns.TypeTXT)
	TypeAAAA  = Type(dns.TypeAAAA)
	TypeSRV   = Type(dns.TypeSRV)
	TypeDNAME = Type(dns.TypeDNAME)
	TypeDS    = Type(dns.TypeDS)
	TypeCAA   = Type(dns.TypeCAA)
	TypeSVCB  = Type(dns.TypeSVCB)
	TypeHTTPS = Type(dns.TypeHTTPS)
	TypeRRSIG = Type(dns.TypeRRSIG)
	TypeNSEC  = Type(dns.TypeNSEC)
	TypeNSEC3 = Type(dns.TypeNSEC3)
	TypeOPT   = Type(dns.TypeOPT)
	TypeIXFR  = Type(dns.TypeIXFR)
	TypeAXFR  = Type(dns.TypeAXFR)
	TypeANY   = Type(dns.TypeANY)
)

func (t Type) String() string {
	if name, ok := dns.TypeToString[uint16(t)]; ok {
		return name
	}
	return fmt.Sprintf("TYPE%d", uint16(t))
}

// valueHelp says what to write as a value of a type.
type valueHelp struct{ expected, example string }

func (h valueHelp) String() string { return h.expected + ", such as " + h.example }

var (
	oneName = valueHelp{"a full name with its trailing dot", "www.example.com."}
	strs    = valueHelp{"one or more strings, each in double quotes", `"one" "two"`}
)

// storedTypes has every type that a record set can have. A node must always load what a
// released version accepted, so a type can be added but not removed. ADR 0002 has the one
// exception, DELEG and DELEGPARAM, from before the first release.
var storedTypes = map[Type]valueHelp{
	TypeA:                    {"an IPv4 address", "192.0.2.1"},
	TypeAAAA:                 {"an IPv6 address", "2001:db8::1"},
	Type(dns.TypeAFSDB):      {"a subtype and a full name with its trailing dot", "1 afs.example.com."},
	Type(dns.TypeAVC):        strs,
	TypeCAA:                  {"flags, a tag of letters and digits, and a value in double quotes", `0 issue "ca.example.net"`},
	Type(dns.TypeCDNSKEY):    {"flags, a protocol, an algorithm and a key in base64", "257 3 13 AQID"},
	Type(dns.TypeCDS):        {"a key tag, an algorithm, a digest type and a digest in hexadecimal", "60485 13 2 0123ab"},
	Type(dns.TypeCERT):       {"a type, a key tag, an algorithm and a certificate in base64", "PGP 0 0 AQID"},
	Type(dns.TypeCLA):        strs,
	TypeCNAME:                oneName,
	Type(dns.TypeCSYNC):      {"a serial number, flags and record types", "66 3 A NS AAAA"},
	Type(dns.TypeDHCID):      {"data in base64", "AQID"},
	Type(dns.TypeDLV):        {"a key tag, an algorithm, a digest type and a digest in hexadecimal", "60485 13 2 0123ab"},
	TypeDNAME:                oneName,
	Type(dns.TypeDNSKEY):     {"flags, a protocol, an algorithm and a key in base64", "257 3 13 AQID"},
	TypeDS:                   {"a key tag, an algorithm, a digest type and a digest in hexadecimal", "60485 13 2 0123ab"},
	Type(dns.TypeDSYNC):      {"a record type, NOTIFY, a port and a full name with its trailing dot", "CDS NOTIFY 53 scan.example.com."},
	Type(dns.TypeEID):        {"data in hexadecimal", "0123ab"},
	Type(dns.TypeEUI48):      {"an address", "00-00-5e-00-53-2a"},
	Type(dns.TypeEUI64):      {"an address", "00-00-5e-ef-10-00-00-2a"},
	Type(dns.TypeGID):        {"a number", "1000"},
	Type(dns.TypeGPOS):       {"a longitude, a latitude and an altitude", "-32.6882 116.8652 10.0"},
	Type(dns.TypeHINFO):      {"a CPU and an operating system", `"AMD64" "Linux"`},
	Type(dns.TypeHIP):        {"an algorithm, a host identity tag in hexadecimal, a key in base64 and any rendezvous servers", "2 200100107b1a74df AQID rvs.example.com."},
	Type(dns.TypeHTTPS):      {"a priority, a full name with its trailing dot and any parameters", "1 . alpn=h2,h3"},
	Type(dns.TypeIPN):        {"a number", "1000"},
	Type(dns.TypeISDN):       {"an address and an optional subaddress", `"150862028003217" "004"`},
	Type(dns.TypeKEY):        {"flags, a protocol, an algorithm and a key in base64", "256 3 13 AQID"},
	Type(dns.TypeKX):         {"a preference and a full name with its trailing dot", "10 kx.example.com."},
	Type(dns.TypeL32):        {"a preference and an IPv4 address", "10 192.0.2.1"},
	Type(dns.TypeL64):        {"a preference and four groups of four hexadecimal digits", "10 2001:0db8:1140:1000"},
	Type(dns.TypeLOC):        {"a latitude, a longitude and an altitude in metres", "42 21 54 N 71 6 18 W 24m"},
	Type(dns.TypeLP):         {"a preference and a full name with its trailing dot", "10 l64.example.com."},
	Type(dns.TypeMB):         oneName,
	Type(dns.TypeMD):         oneName,
	Type(dns.TypeMF):         oneName,
	Type(dns.TypeMG):         oneName,
	Type(dns.TypeMINFO):      {"two full names with their trailing dots", "owner.example.com. errors.example.com."},
	Type(dns.TypeMR):         oneName,
	TypeMX:                   {"a preference and a full name with its trailing dot", "10 mail.example.com."},
	Type(dns.TypeNAPTR):      {"an order, a preference, three strings in double quotes and a full name with its trailing dot", `100 10 "s" "SIP+D2U" "" _sip._udp.example.com.`},
	Type(dns.TypeNID):        {"a preference and four groups of four hexadecimal digits", "10 0014:4fff:ff20:ee64"},
	Type(dns.TypeNIMLOC):     {"data in hexadecimal", "0123ab"},
	Type(dns.TypeNINFO):      strs,
	TypeNS:                   oneName,
	Type(dns.TypeNSAPPTR):    oneName,
	Type(dns.TypeOPENPGPKEY): {"a key in base64", "AQID"},
	TypePTR:                  oneName,
	Type(dns.TypePX):         {"a preference and two full names with their trailing dots", "10 example.com. px.example.com."},
	Type(dns.TypeRESINFO):    strs,
	Type(dns.TypeRKEY):       {"flags, a protocol, an algorithm and a key in base64", "0 3 13 AQID"},
	Type(dns.TypeRP):         {"a mailbox written as a name and a full name, each with its trailing dot", "joe.example.com. info.example.com."},
	Type(dns.TypeRT):         {"a preference and a full name with its trailing dot", "10 relay.example.com."},
	Type(dns.TypeSMIMEA):     {"a usage, a selector, a matching type and data in hexadecimal", "3 1 1 0123ab"},
	Type(dns.TypeSPF):        strs,
	TypeSRV:                  {"a priority, a weight, a port and a full name with its trailing dot", "0 5 5060 sip.example.com."},
	Type(dns.TypeSSHFP):      {"an algorithm, a type and a fingerprint in hexadecimal", "4 2 0123ab"},
	Type(dns.TypeSVCB):       {"a priority, a full name with its trailing dot and any parameters", "1 dns.example.com. alpn=dot"},
	Type(dns.TypeTA):         {"a key tag, an algorithm, a digest type and a digest in hexadecimal", "60485 13 2 0123ab"},
	Type(dns.TypeTALINK):     {"two full names with their trailing dots", "a.example.com. c.example.com."},
	Type(dns.TypeTLSA):       {"a usage, a selector, a matching type and data in hexadecimal", "3 1 1 0123ab"},
	TypeTXT:                  strs,
	Type(dns.TypeUID):        {"a number", "1000"},
	Type(dns.TypeUINFO):      {"one string in double quotes", `"guest"`},
	Type(dns.TypeURI):        {"a priority, a weight and a URI in double quotes", `10 1 "https://www.example.com/"`},
	Type(dns.TypeWALLET):     strs,
	Type(dns.TypeX25):        {"an address of digits", "311061700956"},
}

// refusedTypes has why each other type that the library knows cannot be stored.
var refusedTypes = func() map[uint16]string {
	refused := map[uint16]string{
		dns.TypeSOA:    "the zone's own soa settings make that record",
		dns.TypeNULL:   "RFC 1035 does not allow that type in a zone",
		dns.TypeZONEMD: "it is a digest of one version of the zone, and storing it already makes a new version",
		// The library would serve these with private numbers, which it has from drafts.
		dns.TypeDELEG:      "the DNS library does not have its assigned number, 61440, yet",
		dns.TypeDELEGPARAM: "the DNS library does not have its assigned number, 54, yet",
	}
	for reason, types := range map[string][]uint16{
		"that type only exists in a question": {dns.TypeANY, dns.TypeAXFR, dns.TypeIXFR},
		"that type only exists in a message":  {dns.TypeOPT, dns.TypeTSIG, dns.TypeTKEY, dns.TypeNXNAME},
		"signing a zone makes that type, and Cadastre does not sign its zones": {
			dns.TypeRRSIG, dns.TypeNSEC, dns.TypeNSEC3, dns.TypeNSEC3PARAM, dns.TypeSIG, dns.TypeNXT,
		},
	} {
		for _, t := range types {
			refused[t] = reason
		}
	}
	return refused
}()

var typesByName = func() map[string]Type {
	byName := map[string]Type{}
	for t := range storedTypes {
		byName[t.String()] = t
	}
	return byName
}()

// ParseType reads the name of a type that a record set can have.
func ParseType(text string) (Type, error) {
	if t, ok := typesByName[text]; ok {
		return t, nil
	}
	if reason, ok := refusedTypes[dns.StringToType[text]]; ok {
		return 0, fmt.Errorf("a record set cannot have the type %s: %s", text, reason)
	}
	return 0, fmt.Errorf("%q is not a supported record type", text)
}

// ParseAnyType reads what String writes, also for a type that no record set can
// have or that got its name since.
func ParseAnyType(text string) (Type, error) {
	if t, ok := dns.StringToType[text]; ok {
		return Type(t), nil
	}
	if digits, ok := strings.CutPrefix(text, "TYPE"); ok {
		if t, err := strconv.ParseUint(digits, 10, 16); err == nil {
			return Type(t), nil
		}
	}
	return 0, fmt.Errorf("%q is not a record type", text)
}

// IsStored reports whether a record set can have the type.
func (t Type) IsStored() bool { return storedTypes[t].expected != "" }

// IsForOneAnswer reports whether a question of this type asks for records that
// fit in one answer. The others are transfers and types that only have a
// meaning between two servers (RFC 6895, section 3.1).
func (t Type) IsForOneAnswer() bool {
	const firstMeta, lastMeta = 128, 255
	return t != 0 && t != TypeOPT && (t < firstMeta || t > lastMeta || t == TypeANY)
}
