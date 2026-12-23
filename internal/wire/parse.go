package wire

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/deleg"
	"codeberg.org/miekg/dns/deleg/delegutil"
	"codeberg.org/miekg/dns/rdata"
	"codeberg.org/miekg/dns/svcb"
	"codeberg.org/miekg/dns/svcb/svcbutil"
)

// rule is what one type needs beyond what the library does for every type.
type rule struct {
	// form is for a type in which the library accepts more than it reads. It
	// matches the fields of a value with one space between them.
	form *regexp.Regexp
	// read is for a type whose strings the library splits in the wrong place or
	// limits to 255 bytes.
	read func(fields []string) (dns.RDATA, error)
	// keyName is for a type with parameters, which can have a name or a number.
	keyName func(uint16) string
	// startsWithData is set when the library takes a first word with a space
	// after it for the owner's name, unless a space comes first.
	startsWithData bool
	// checkAndSort refuses mistakes that the library accepts, and sorts what has
	// only one order on the wire.
	checkAndSort func(rr dns.RR, fields []string) error
	// foldCase changes a record whose data has text in which case has no meaning.
	foldCase func(rr dns.RR)
}

var rules = func() map[Type]rule {
	const (
		number = `[-+]?\d{1,15}(\.\d{1,15})?`
		angle  = `\d{1,3}( \d{1,2}( \d{1,2}(\.\d{1,15})?)?)? `
	)
	node := regexp.MustCompile(`^\S+ ([[:xdigit:]]{4}:){3}[[:xdigit:]]{4}$`)
	return map[Type]rule{
		TypeAAAA: {checkAndSort: func(rr dns.RR, _ []string) error {
			if hasZone(rr.(*dns.AAAA).Addr) {
				return errAddressZone
			}
			return nil
		}},
		TypeCAA: {
			form:     regexp.MustCompile(`^\S+ [[:alnum:]]+ `),
			read:     readCAA,
			foldCase: func(rr dns.RR) { caa := rr.(*dns.CAA); caa.Tag = strings.ToLower(caa.Tag) },
		},
		Type(dns.TypeCSYNC): {checkAndSort: func(rr dns.RR, _ []string) error {
			csync := rr.(*dns.CSYNC)
			slices.Sort(csync.TypeBitMap)
			csync.TypeBitMap = slices.Compact(csync.TypeBitMap)
			return nil
		}},
		Type(dns.TypeDELEG): {
			keyName: delegutil.KeyToString, startsWithData: true,
			checkAndSort: func(rr dns.RR, _ []string) error { return checkAndSortDelegation(&rr.(*dns.DELEG).DELEG) },
		},
		Type(dns.TypeDELEGPARAM): {
			keyName: delegutil.KeyToString, startsWithData: true,
			checkAndSort: func(rr dns.RR, _ []string) error { return checkAndSortDelegation(&rr.(*dns.DELEGPARAM).DELEG.DELEG) },
		},
		Type(dns.TypeDHCID): {startsWithData: true},
		Type(dns.TypeEID):   {startsWithData: true},
		Type(dns.TypeGPOS):  {form: regexp.MustCompile(`^` + number + ` ` + number + ` ` + number + `$`)},
		Type(dns.TypeHINFO): {read: readHINFO},
		Type(dns.TypeHIP): {checkAndSort: func(rr dns.RR, _ []string) error {
			if len(rr.(*dns.HIP).Hit) > 2*255 {
				return errors.New("the host identity tag is longer than 255 bytes")
			}
			return nil
		}},
		Type(dns.TypeHTTPS): {
			keyName:      svcbutil.KeyToString,
			checkAndSort: func(rr dns.RR, _ []string) error { return checkAndSortService(&rr.(*dns.HTTPS).SVCB.SVCB) },
		},
		Type(dns.TypeISDN): {read: readISDN},
		Type(dns.TypeL64):  {form: node},
		Type(dns.TypeLOC): {
			form:         regexp.MustCompile(`^` + angle + `[NSns] ` + angle + `[EWew] ` + number + `[Mm]?( [\d.]+[Mm]?){0,3}$`),
			checkAndSort: func(_ dns.RR, fields []string) error { return checkAltitude(fields) },
		},
		Type(dns.TypeNID):        {form: node},
		Type(dns.TypeNIMLOC):     {startsWithData: true},
		Type(dns.TypeOPENPGPKEY): {startsWithData: true},
		// The library also takes the names of DNSSEC algorithms, whose numbers differ.
		Type(dns.TypeSSHFP): {form: regexp.MustCompile(`^\d+ \d+ `)},
		Type(dns.TypeSVCB): {
			keyName:      svcbutil.KeyToString,
			checkAndSort: func(rr dns.RR, _ []string) error { return checkAndSortService(&rr.(*dns.SVCB).SVCB) },
		},
		Type(dns.TypeUINFO): {read: readUINFO},
		Type(dns.TypeURI):   {read: readURI},
		Type(dns.TypeX25):   {form: regexp.MustCompile(`^\d+$`)},
	}
}()

var errSyntax = errors.New("syntax")

// ParseData reads a value in zone-file syntax. Names in it must be full.
func ParseData(t Type, text string) (Data, error) {
	data, err := parseData(t, text)
	if errors.Is(err, errSyntax) {
		err = fmt.Errorf("expected %s", storedTypes[uint16(t)])
	}
	if err != nil {
		return Data{}, fmt.Errorf("%q is not a valid %s value: %w", text, t, err)
	}
	return data, nil
}

func parseData(t Type, text string) (Data, error) {
	if err := checkOneValue(text); err != nil {
		return Data{}, err
	}
	rr, err := parseRR(t, text)
	if err != nil {
		return Data{}, err
	}
	data := Data{rr: rr}
	err = eachName(rr, func(text string, isMailbox bool) (string, error) {
		if isMailbox {
			mailbox, err := ParseMailbox(text)
			return mailbox.escaped, err
		}
		name, err := ParseName(text)
		if data.target == "" {
			data.target = name
		}
		return string(name), err
	})
	if err != nil {
		return Data{}, err
	}
	data.canonical, err = pack(canonicalForm(t, rr))
	return data, err
}

func parseRR(t Type, text string) (dns.RR, error) {
	rule := rules[t]
	fields, isClosed := splitFields(text)
	if rule.form != nil && !rule.form.MatchString(strings.Join(fields, " ")) {
		return nil, errSyntax
	}
	if rule.keyName != nil {
		if err := checkKeyNumbers(text, rule.keyName); err != nil {
			return nil, err
		}
	}
	value, err := readValue(t, text, fields, isClosed)
	if err != nil {
		return nil, errSyntax
	}
	rr := dns.TypeToRR[uint16(t)]()
	dns.TypeToRDATA[uint16(t)](rr, value)
	if hasEmptyList(rr) {
		return nil, errSyntax
	}
	if rule.checkAndSort != nil {
		return rr, rule.checkAndSort(rr, fields)
	}
	return rr, nil
}

func pack(rr dns.RR) (string, error) {
	*rr.Header() = dns.Header{Name: "."}
	m := dns.Msg{Answer: []dns.RR{rr}}
	if err := m.Pack(); err != nil {
		if rr.Len() > dns.MaxMsgSize-dns.MsgHeaderSize {
			return "", errors.New("it does not fit in a DNS message")
		}
		return "", errSyntax
	}
	return string(m.Data), nil
}

func readValue(t Type, text string, fields []string, isClosed bool) (dns.RDATA, error) {
	rule := rules[t]
	if rule.read != nil {
		if !isClosed {
			return nil, errSyntax
		}
		return rule.read(fields)
	}
	if rule.startsWithData {
		text = " " + text
	}
	const noOrigin = ""
	return dns.NewData(uint16(t), text, noOrigin)
}

func readCAA(fields []string) (dns.RDATA, error) {
	if len(fields) != 3 {
		return nil, errSyntax
	}
	flags, err := strconv.ParseUint(fields[0], 10, 8)
	return rdata.CAA{Flag: uint8(flags), Tag: fields[1], Value: unescape(fields[2])}, err
}

func readURI(fields []string) (dns.RDATA, error) {
	if len(fields) != 3 || fields[2] == "" {
		return nil, errSyntax
	}
	priority, badPriority := strconv.ParseUint(fields[0], 10, 16)
	weight, badWeight := strconv.ParseUint(fields[1], 10, 16)
	return rdata.URI{Priority: uint16(priority), Weight: uint16(weight), Target: unescape(fields[2])}, cmp.Or(badPriority, badWeight)
}

func readHINFO(fields []string) (dns.RDATA, error) {
	if len(fields) != 2 {
		return nil, errSyntax
	}
	return rdata.HINFO{Cpu: fields[0], Os: fields[1]}, nil
}

func readISDN(fields []string) (dns.RDATA, error) {
	if len(fields) != 1 && len(fields) != 2 {
		return nil, errSyntax
	}
	return rdata.ISDN{Address: fields[0], SubAddress: strings.Join(fields[1:], "")}, nil
}

func readUINFO(fields []string) (dns.RDATA, error) {
	if len(fields) != 1 {
		return nil, errSyntax
	}
	return rdata.UINFO{Uinfo: fields[0]}, nil
}

// splitFields returns the words and quoted strings of a value, with their
// escapes, and whether every quote is closed. It leaves out parentheses, which
// only group.
func splitFields(text string) (fields []string, isClosed bool) {
	var field []byte
	quoted := false
	finish := func() {
		if len(field) > 0 || quoted {
			fields = append(fields, string(field))
		}
		field = field[:0]
	}
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			_, width, _ := parseEscape(text[i+1:])
			field = append(field, text[i:i+1+width]...)
			i += width
		case c == '"':
			finish()
			quoted = !quoted
		case quoted:
			field = append(field, c)
		case c == ' ':
			finish()
		case c != '(' && c != ')':
			field = append(field, c)
		}
	}
	finish()
	return fields, !quoted
}

// hasEmptyList finds a value that ends before its data, or its strings, start.
func hasEmptyList(rr dns.RR) bool {
	found := false
	eachField(reflect.ValueOf(rr), func(field reflect.Value, tag string) {
		switch tag {
		case "hex", "base64", "txt":
			found = found || field.Len() == 0
		}
	})
	return found
}

// eachName replaces every name in a record's data.
func eachName(rr dns.RR, replace func(text string, isMailbox bool) (string, error)) error {
	var failure error
	eachField(reflect.ValueOf(rr), func(field reflect.Value, tag string) {
		if tag != "name" && tag != "cname" && tag != "mname" {
			return
		}
		names := []reflect.Value{field}
		if field.Kind() == reflect.Slice {
			names = nil
			for i := range field.Len() {
				names = append(names, field.Index(i))
			}
		}
		for _, name := range names {
			replaced, err := replace(name.String(), tag == "mname")
			if failure = cmp.Or(failure, err); err == nil {
				name.SetString(replaced)
			}
		}
	})
	return failure
}

// eachField visits the fields of a record's data that have one of the library's
// tags, which say how a field is encoded.
func eachField(v reflect.Value, visit func(field reflect.Value, tag string)) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		eachField(v.Elem(), visit)
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if tag := field.Tag.Get("dns"); tag != "" {
				visit(v.Field(i), tag)
			}
			isList := field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Interface
			if field.Anonymous || isList {
				eachField(v.Field(i), visit)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			eachField(v.Index(i), visit)
		}
	}
}

// canonicalForm is the same for every spelling of a record.
func canonicalForm(t Type, rr dns.RR) dns.RR {
	rr = rr.Clone()
	eachName(rr, func(text string, _ bool) (string, error) { return string(Name(text).Key()), nil })
	if foldCase := rules[t].foldCase; foldCase != nil {
		foldCase(rr)
	}
	return rr
}

var errAddressZone = errors.New("an address in DNS has no zone")

func hasZone(address netip.Addr) bool { return address.Zone() != "" }

func unescape(text string) string {
	var plain []byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' {
			decoded, width, _ := parseEscape(text[i+1:])
			c = decoded
			i += width
		}
		plain = append(plain, c)
	}
	return string(plain)
}

// checkAltitude finds an altitude that does not fit in its 32 bits, which the
// library would convert in a way that depends on the processor.
func checkAltitude(fields []string) error {
	altitude := fields[1+slices.IndexFunc(fields, func(f string) bool { return strings.EqualFold(f, "E") || strings.EqualFold(f, "W") })]
	metres, err := strconv.ParseFloat(strings.TrimRight(altitude, "Mm"), 64)
	if err != nil || metres < -100000 || metres > 42849672.95 {
		return errors.New("the altitude is not between -100000 and 42849672.95 metres")
	}
	return nil
}

// checkAndSortService checks the parameters of a service and puts them in the order
// that they have on the wire (RFC 9460, sections 2.2 and 8).
func checkAndSortService(s *rdata.SVCB) error {
	if s.Priority == 0 && len(s.Value) > 0 {
		return errors.New("a priority of 0 makes an alias, which has no parameters")
	}
	name := svcbutil.KeyToString
	if err := sortParameters(s.Value, svcbutil.PairToKey, name); err != nil {
		return err
	}
	given := func(key uint16) bool {
		return slices.ContainsFunc(s.Value, func(p svcb.Pair) bool { return svcbutil.PairToKey(p) == key })
	}
	for _, pair := range s.Value {
		switch pair := pair.(type) {
		case *svcb.MANDATORY:
			slices.Sort(pair.Key)
			if len(pair.Key) == 0 || len(slices.Compact(slices.Clone(pair.Key))) != len(pair.Key) {
				return errors.New("mandatory must list one or more parameters, each once")
			}
			for _, key := range pair.Key {
				if key == svcb.KeyMandatory || !given(key) {
					return errors.New("mandatory lists a parameter that is not one of the others in the value")
				}
			}
		case *svcb.ALPN:
			if len(pair.Alpn) == 0 {
				return errors.New("alpn has no value")
			}
		case *svcb.ECHCONFIG:
			if len(pair.ECH) == 0 {
				return errors.New("ech has no value")
			}
		case *svcb.NODEFAULTALPN:
			if !given(svcb.KeyAlpn) {
				return errors.New("no-default-alpn needs alpn beside it")
			}
		case *svcb.IPV6HINT:
			if slices.ContainsFunc(pair.Hint, hasZone) {
				return errAddressZone
			}
		}
	}
	return nil
}

func checkAndSortDelegation(d *rdata.DELEG) error {
	for _, info := range d.Value {
		if addresses, ok := info.(*deleg.SERVERIPV6); ok {
			if slices.ContainsFunc(addresses.IPs, hasZone) {
				return errAddressZone
			}
		}
	}
	return sortParameters(d.Value, delegutil.InfoToKey, delegutil.KeyToString)
}

func sortParameters[P any](parameters []P, key func(P) uint16, name func(uint16) string) error {
	slices.SortStableFunc(parameters, func(a, b P) int { return cmp.Compare(key(a), key(b)) })
	for i := 1; i < len(parameters); i++ {
		if k := key(parameters[i]); k == key(parameters[i-1]) {
			return fmt.Errorf("the parameter %s is there more than once", name(k))
		}
	}
	return nil
}

var (
	numberedKey       = regexp.MustCompile(`(?:^|[ ,="(])key([-+]?\d+)`)
	numberedParameter = regexp.MustCompile(`(?:^|[ (])key(\d+)\b`)
	quotedString      = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
)

// checkKeyNumbers finds the numbers of parameters that the library would cut to
// 16 bits, and those of parameters that have a name. A value after such a number
// is in wire format (RFC 9460, section 2.1), but the library reads it as if it
// came after the name.
func checkKeyNumbers(text string, name func(uint16) string) error {
	for _, match := range numberedKey.FindAllStringSubmatch(text, -1) {
		if _, err := strconv.ParseUint(match[1], 10, 16); err != nil {
			return fmt.Errorf("key%s is not a parameter; the number goes up to 65534", match[1])
		}
	}
	for _, match := range numberedParameter.FindAllStringSubmatch(quotedString.ReplaceAllString(text, `""`), -1) {
		number, _ := strconv.ParseUint(match[1], 10, 16)
		if known := name(uint16(number)); known != "" && !strings.HasPrefix(known, "key") {
			return fmt.Errorf("write %s instead of key%s, with its value in the usual form", known, match[1])
		}
	}
	return nil
}
