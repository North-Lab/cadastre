package wire

import (
	"math"
	"net/netip"
	"time"

	"codeberg.org/miekg/dns"
)

// Updater takes the DNS updates (RFC 2136) that a server gets.
type Updater interface {
	// Allows reports whether the client may ask for anything.
	Allows(client netip.Addr) bool
	// Key finds the key of that name. The code is Success or what to answer.
	Key(name Name) (Key, Code)
	// Update makes an update with a good signature, and returns what to answer.
	Update(Update) Code
	// LogRefusal is called for an update that does not get as far as Update. The
	// name of the key is empty for one without a signature.
	LogRefusal(client netip.Addr, key Name, code Code)
}

type Update struct {
	Client  netip.Addr
	KeyName Name
	// Key is the one that the signature was checked with.
	Key Key
	// Signature is the MAC in hexadecimal. No two messages have the same one.
	Signature string
	// ValidUntil is when the signature becomes too old.
	ValidUntil    time.Time
	Zone          Name
	Prerequisites []Prerequisite
	Steps         []Step
}

// Condition is one of those in RFC 2136, section 2.4. The Raft log has these
// texts, so they never change.
type Condition string

const (
	NameExists   Condition = "name-exists"
	NameIsAbsent Condition = "name-is-absent"
	SetExists    Condition = "record-set-exists"
	SetIsAbsent  Condition = "record-set-is-absent"
	// SetHolds is about one value. Together, those of one name and type must be
	// the whole record set.
	SetHolds Condition = "record-set-holds"
)

type Prerequisite struct {
	Condition Condition
	Name      Name
	Type      Type
	Value     Data
}

// Action is one of those in RFC 2136, section 2.5. The Raft log has these texts,
// so they never change.
type Action string

const (
	AddValue    Action = "add-value"
	DeleteValue Action = "delete-value"
	DeleteSet   Action = "delete-record-set"
	DeleteName  Action = "delete-name"
)

type Step struct {
	Action Action
	Name   Name
	Type   Type
	TTL    uint32
	Value  Data
}

func (s *server) serveUpdate(w dns.ResponseWriter, m *dns.Msg) {
	client := clientAddress(w.RemoteAddr())
	if !s.updates.Allows(client) {
		s.replyToUpdate(w, m, Refused, nil, nil)
		return
	}
	t := signatureOf(m)
	if t == nil {
		s.updates.LogRefusal(client, "", Refused)
		s.replyToUpdate(w, m, Refused, nil, nil)
		return
	}
	layout := inspectUpdate(m.Data[dns.MsgPrefixSize:])
	name := Name(t.Hdr.Name).Key()
	refuse := func(code Code, key *Key) {
		s.updates.LogRefusal(client, name, code)
		s.replyToUpdate(w, m, code, t, key)
	}
	if !layout.signatureIsLast || t.Hdr.Class != dns.ClassANY {
		refuse(FormatError, nil)
		return
	}
	key, code := s.updates.Key(name)
	if code != Success {
		refuse(code, nil)
		return
	}
	switch code := verify(m, t, key); code {
	case Success:
	case FormatError:
		refuse(code, nil)
		return
	default:
		refuse(code, &key)
		return
	}
	update, code := readUpdate(m, layout.dataSizes)
	if code != Success {
		refuse(code, &key)
		return
	}
	update.Client, update.KeyName, update.Key, update.Signature = client, name, key, t.MAC
	update.ValidUntil = time.Unix(int64(t.TimeSigned)+int64(t.Fudge), 0)
	s.replyToUpdate(w, m, s.updates.Update(update), t, &key)
}

// replyToUpdate signs the response if there is a key. A response about a bad key
// or signature has the record t without a signature (RFC 8945, section 5.3.2).
func (s *server) replyToUpdate(w dns.ResponseWriter, m *dns.Msg, code Code, t *dns.TSIG, key *Key) {
	if code == BadKey || code == BadSignature {
		key = nil
	}
	becomeResponse(m)
	response := Response{Code: code}
	if code.IsAboutSignature() {
		response.Code = NotAuthoritative
	}
	fill(m, response)
	if t != nil && (key != nil || code.IsAboutSignature()) {
		m.Pseudo = []dns.RR{responseSignature(t, code)}
	}
	err := m.Pack()
	if err == nil && key != nil {
		err = dns.TSIGSign(m, signer{*key}, &dns.TSIGOption{RequestMAC: t.MAC})
	}
	if err != nil {
		s.logUnpackable(m, err)
		return
	}
	m.WriteTo(w)
}

// updateLayout is what the library does not tell about a message.
type updateLayout struct {
	// dataSizes has the size of the data of each prerequisite, and then of each
	// step. The library gives a record without data the zero value of its type,
	// which can also be real data.
	dataSizes []int
	// signatureIsLast is false if there is a record after the signature, which
	// it would not cover.
	signatureIsLast bool
}

// inspectUpdate reads a message that checkNames has accepted.
func inspectUpdate(message []byte) updateLayout {
	r := rawReader{message: message, offset: 4}
	questions, prerequisites, steps, additional := r.number(2), r.number(2), r.number(2), r.number(2)
	for range questions {
		r.name()
		r.skip(4)
	}
	var layout updateLayout
	for range prerequisites + steps {
		_, size := r.skipRecord()
		layout.dataSizes = append(layout.dataSizes, size)
	}
	for range additional {
		recordType, _ := r.skipRecord()
		layout.signatureIsLast = recordType == int(dns.TypeTSIG)
	}
	return layout
}

func (r *rawReader) skipRecord() (recordType, size int) {
	r.name()
	recordType = r.number(2)
	r.skip(6)
	size = r.number(2)
	r.skip(size)
	return recordType, size
}

// readUpdate checks the form of an update as RFC 2136, sections 3.1, 3.2 and
// 3.4.1, describe. The code is Success or what to answer.
func readUpdate(m *dns.Msg, dataSizes []int) (Update, Code) {
	zone := m.Question[0]
	switch {
	case questionType(zone) != TypeSOA:
		return Update{}, FormatError
	case zone.Header().Class != dns.ClassINET:
		return Update{}, NotAuthoritative
	}
	update := Update{Zone: Name(zone.Header().Name)}
	for i, rr := range m.Answer {
		prerequisite, code := readPrerequisite(rr, dataSizes[i] > 0, update.Zone.Key())
		if code != Success {
			return Update{}, code
		}
		update.Prerequisites = append(update.Prerequisites, prerequisite)
	}
	for i, rr := range m.Ns {
		step, code := readStep(rr, dataSizes[len(m.Answer)+i] > 0, update.Zone.Key())
		if code != Success {
			return Update{}, code
		}
		update.Steps = append(update.Steps, step)
	}
	return update, Success
}

func readPrerequisite(rr dns.RR, hasData bool, zone Name) (Prerequisite, Code) {
	header := rr.Header()
	p := Prerequisite{Name: Name(header.Name), Type: questionType(rr)}
	if header.TTL != 0 || !p.Type.IsForOneAnswer() {
		return p, FormatError
	}
	if _, ok := p.Name.Key().LabelsBelow(zone); !ok {
		return p, NotZone
	}
	switch {
	case header.Class == dns.ClassANY && !hasData:
		p.Condition = SetExists
		if p.Type == TypeANY {
			p.Condition = NameExists
		}
	case header.Class == dns.ClassNONE && !hasData:
		p.Condition = SetIsAbsent
		if p.Type == TypeANY {
			p.Condition = NameIsAbsent
		}
	case header.Class == dns.ClassINET && hasData && p.Type != TypeANY:
		p.Condition = SetHolds
		p.Value = dataOf(rr)
	default:
		return p, FormatError
	}
	return p, Success
}

func readStep(rr dns.RR, hasData bool, zone Name) (Step, Code) {
	header := rr.Header()
	s := Step{Name: Name(header.Name), Type: questionType(rr)}
	if _, ok := s.Name.Key().LabelsBelow(zone); !ok {
		return s, NotZone
	}
	if !s.Type.IsForOneAnswer() {
		return s, FormatError
	}
	switch {
	case header.Class == dns.ClassINET && hasData && s.Type != TypeANY:
		s.Action, s.TTL, s.Value = AddValue, usableTTL(header.TTL), dataOf(rr)
	case header.TTL != 0:
		return s, FormatError
	case header.Class == dns.ClassANY && !hasData:
		s.Action = DeleteSet
		if s.Type == TypeANY {
			s.Action = DeleteName
		}
	case header.Class == dns.ClassNONE && hasData && s.Type != TypeANY:
		s.Action, s.Value = DeleteValue, dataOf(rr)
	default:
		return s, FormatError
	}
	return s, Success
}

func dataOf(rr dns.RR) Data { return Data{rr: rr, target: targetOf(rr)} }

// usableTTL reads a TTL as RFC 2181, section 8, says.
func usableTTL(ttl uint32) uint32 {
	if ttl > math.MaxInt32 {
		return 0
	}
	return ttl
}
