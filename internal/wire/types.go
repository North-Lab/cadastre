package wire

import (
	"fmt"
	"maps"

	"codeberg.org/miekg/dns"
)

// Type is a record type, or a type that only a question can have.
type Type uint16

const (
	TypeA     = Type(dns.TypeA)
	TypeNS    = Type(dns.TypeNS)
	TypeCNAME = Type(dns.TypeCNAME)
	TypeSOA   = Type(dns.TypeSOA)
	TypeMX    = Type(dns.TypeMX)
	TypeTXT   = Type(dns.TypeTXT)
	TypeAAAA  = Type(dns.TypeAAAA)
	TypeSRV   = Type(dns.TypeSRV)
	TypeDNAME = Type(dns.TypeDNAME)
	TypeDS    = Type(dns.TypeDS)
	TypeCAA   = Type(dns.TypeCAA)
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

const (
	oneName = "a full name with its trailing dot, such as www.example.com."
	strs    = "one or more strings, each in double quotes"
)

// storedTypes has every type that a record set can have, with what to expect
// in its value. A node must always load what it once accepted, so a type can
// be added but not removed.
var storedTypes = map[uint16]string{
	dns.TypeA:          "an IPv4 address",
	dns.TypeAAAA:       "an IPv6 address",
	dns.TypeAFSDB:      "a subtype and a full name with its trailing dot, such as 1 afs.example.com.",
	dns.TypeAVC:        strs,
	dns.TypeCAA:        `flags, a tag of letters and digits, and a value in double quotes, such as 0 issue "ca.example.net"`,
	dns.TypeCDNSKEY:    "flags, a protocol, an algorithm and a key in base64, such as 257 3 13 AQID",
	dns.TypeCDS:        "a key tag, an algorithm, a digest type and a digest in hexadecimal, such as 60485 13 2 0123ab",
	dns.TypeCERT:       "a type, a key tag, an algorithm and a certificate in base64, such as PGP 0 0 AQID",
	dns.TypeCLA:        strs,
	dns.TypeCNAME:      oneName,
	dns.TypeCSYNC:      "a serial number, flags and record types, such as 66 3 A NS AAAA",
	dns.TypeDELEG:      "parameters, such as server-name=ns1.example.net.",
	dns.TypeDELEGPARAM: "parameters, such as server-ipv4=192.0.2.1",
	dns.TypeDHCID:      "data in base64",
	dns.TypeDLV:        "a key tag, an algorithm, a digest type and a digest in hexadecimal, such as 60485 13 2 0123ab",
	dns.TypeDNAME:      oneName,
	dns.TypeDNSKEY:     "flags, a protocol, an algorithm and a key in base64, such as 257 3 13 AQID",
	dns.TypeDS:         "a key tag, an algorithm, a digest type and a digest in hexadecimal, such as 60485 13 2 0123ab",
	dns.TypeDSYNC:      "a record type, NOTIFY, a port and a full name with its trailing dot, such as CDS NOTIFY 53 scan.example.com.",
	dns.TypeEID:        "data in hexadecimal",
	dns.TypeEUI48:      "an address such as 00-00-5e-00-53-2a",
	dns.TypeEUI64:      "an address such as 00-00-5e-ef-10-00-00-2a",
	dns.TypeGID:        "a number",
	dns.TypeGPOS:       "a longitude, a latitude and an altitude, such as -32.6882 116.8652 10.0",
	dns.TypeHINFO:      `a CPU and an operating system, such as "AMD64" "Linux"`,
	dns.TypeHIP:        "an algorithm, a host identity tag in hexadecimal, a key in base64 and any rendezvous servers, such as 2 200100107b1a74df AQID rvs.example.com.",
	dns.TypeHTTPS:      "a priority, a full name with its trailing dot and any parameters, such as 1 . alpn=h2,h3",
	dns.TypeIPN:        "a number",
	dns.TypeISDN:       `an address and an optional subaddress, such as "150862028003217" "004"`,
	dns.TypeKEY:        "flags, a protocol, an algorithm and a key in base64, such as 256 3 13 AQID",
	dns.TypeKX:         "a preference and a full name with its trailing dot, such as 10 kx.example.com.",
	dns.TypeL32:        "a preference and an IPv4 address, such as 10 192.0.2.1",
	dns.TypeL64:        "a preference and four groups of four hexadecimal digits, such as 10 2001:0db8:1140:1000",
	dns.TypeLOC:        "a latitude, a longitude and an altitude in metres, such as 42 21 54 N 71 6 18 W 24m",
	dns.TypeLP:         "a preference and a full name with its trailing dot, such as 10 l64.example.com.",
	dns.TypeMB:         oneName,
	dns.TypeMD:         oneName,
	dns.TypeMF:         oneName,
	dns.TypeMG:         oneName,
	dns.TypeMINFO:      "two full names with their trailing dots, such as owner.example.com. errors.example.com.",
	dns.TypeMR:         oneName,
	dns.TypeMX:         "a preference and a full name with its trailing dot, such as 10 mail.example.com.",
	dns.TypeNAPTR:      `an order, a preference, three strings in double quotes and a full name with its trailing dot, such as 100 10 "s" "SIP+D2U" "" _sip._udp.example.com.`,
	dns.TypeNID:        "a preference and four groups of four hexadecimal digits, such as 10 0014:4fff:ff20:ee64",
	dns.TypeNIMLOC:     "data in hexadecimal",
	dns.TypeNINFO:      strs,
	dns.TypeNS:         oneName,
	dns.TypeNSAPPTR:    oneName,
	dns.TypeOPENPGPKEY: "a key in base64",
	dns.TypePTR:        oneName,
	dns.TypePX:         "a preference and two full names with their trailing dots, such as 10 example.com. px.example.com.",
	dns.TypeRESINFO:    strs,
	dns.TypeRKEY:       "flags, a protocol, an algorithm and a key in base64, such as 0 3 13 AQID",
	dns.TypeRP:         "a mailbox written as a name and a full name, each with its trailing dot, such as joe.example.com. info.example.com.",
	dns.TypeRT:         "a preference and a full name with its trailing dot, such as 10 relay.example.com.",
	dns.TypeSMIMEA:     "a usage, a selector, a matching type and data in hexadecimal, such as 3 1 1 0123ab",
	dns.TypeSPF:        strs,
	dns.TypeSRV:        "a priority, a weight, a port and a full name with its trailing dot, such as 0 5 5060 sip.example.com.",
	dns.TypeSSHFP:      "an algorithm, a type and a fingerprint in hexadecimal, such as 4 2 0123ab",
	dns.TypeSVCB:       "a priority, a full name with its trailing dot and any parameters, such as 1 dns.example.com. alpn=dot",
	dns.TypeTA:         "a key tag, an algorithm, a digest type and a digest in hexadecimal, such as 60485 13 2 0123ab",
	dns.TypeTALINK:     "two full names with their trailing dots, such as a.example.com. c.example.com.",
	dns.TypeTLSA:       "a usage, a selector, a matching type and data in hexadecimal, such as 3 1 1 0123ab",
	dns.TypeTXT:        strs,
	dns.TypeUID:        "a number",
	dns.TypeUINFO:      "one string in double quotes",
	dns.TypeURI:        `a priority, a weight and a URI in double quotes, such as 10 1 "https://www.example.com/"`,
	dns.TypeWALLET:     strs,
	dns.TypeX25:        "an address of digits, such as 311061700956",
}

// refusedTypes has why each other type that the library knows cannot be stored.
var refusedTypes = func() map[uint16]string {
	refused := map[uint16]string{
		dns.TypeSOA:    "the zone's own soa settings make that record",
		dns.TypeNULL:   "RFC 1035 does not allow that type in a zone",
		dns.TypeZONEMD: "it is a digest of one version of the zone, and storing it already makes a new version",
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
	for t := range maps.Keys(storedTypes) {
		byName[Type(t).String()] = Type(t)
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
