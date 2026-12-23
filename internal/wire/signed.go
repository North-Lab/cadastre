package wire

import (
	"net/netip"

	"codeberg.org/miekg/dns"
)

// Keys says who may send messages of one kind that need a signature.
type Keys interface {
	// Allows reports whether the client may ask for anything.
	Allows(client netip.Addr) bool
	// Key finds the key of that name. The code is Success or what to answer.
	Key(name Name) (Key, Code)
	// LogRefusal is called for a message that is refused for its signature or
	// form. The name of the key is empty for one without a signature.
	LogRefusal(client netip.Addr, key Name, code Code)
}

// signedRequest is a message with a good signature, and where its replies go.
type signedRequest struct {
	w         dns.ResponseWriter
	m         *dns.Msg
	client    netip.Addr
	keyName   Name
	key       Key
	signature *dns.TSIG
	layout    messageLayout
	// limit is the size of the largest reply that the client takes.
	limit int
}

// authenticate checks who sent a message. It returns false once it has answered
// one that is refused.
func (s *server) authenticate(w dns.ResponseWriter, m *dns.Msg, keys Keys, limit int) (signedRequest, bool) {
	r := signedRequest{w: w, m: m, client: clientAddress(w.RemoteAddr()), signature: signatureOf(m), limit: limit}
	if !keys.Allows(r.client) {
		s.replyUnsigned(w, m, Refused, nil)
		return r, false
	}
	if r.signature == nil {
		keys.LogRefusal(r.client, "", Refused)
		s.replyUnsigned(w, m, Refused, nil)
		return r, false
	}
	r.keyName = Name(r.signature.Hdr.Name).Key()
	r.layout = inspectLayout(m.Data[dns.MsgPrefixSize:])
	code := FormatError
	if r.layout.signatureIsLast && r.signature.Hdr.Class == dns.ClassANY {
		r.key, code = keys.Key(r.keyName)
	}
	if code != Success {
		keys.LogRefusal(r.client, r.keyName, code)
		s.replyUnsigned(w, m, code, r.signature)
		return r, false
	}
	switch code := verify(m, r.signature, r.key); code {
	case Success:
		return r, true
	case FormatError, BadKey, BadSignature:
		keys.LogRefusal(r.client, r.keyName, code)
		s.replyUnsigned(w, m, code, r.signature)
	default:
		s.refuse(r, keys, code)
	}
	return r, false
}

// refuse answers a message whose sender is known.
func (s *server) refuse(r signedRequest, keys Keys, code Code) {
	keys.LogRefusal(r.client, r.keyName, code)
	s.replySigned(r, Response{Code: code})
}

// replyUnsigned answers a message whose sender is not known. An answer about the
// signature has a TSIG record without a MAC (RFC 8945, section 5.3.2).
func (s *server) replyUnsigned(w dns.ResponseWriter, m *dns.Msg, code Code, signature *dns.TSIG) {
	becomeResponse(m)
	fill(m, Response{Code: headerCode(code)})
	if code.IsAboutSignature() {
		m.Pseudo = []dns.RR{responseSignature(signature, code)}
	}
	if err := m.Pack(); err != nil {
		s.logUnpackable(m, err)
		return
	}
	m.WriteTo(w)
}

// replySigned signs the response, unless it says that the key or the signature is
// bad. A good one stops being good if the key changes in the meantime.
func (s *server) replySigned(r signedRequest, response Response) {
	w, m, code := r.w, r.m, response.Code
	if code == BadKey || code == BadSignature {
		s.replyUnsigned(w, m, code, r.signature)
		return
	}
	becomeResponse(m)
	response.Code = headerCode(code)
	fill(m, response)
	err := r.sign(m, code, &dns.TSIGOption{RequestMAC: r.signature.MAC})
	if err == nil && len(response.Answer) > 0 && len(m.Data)-dns.MsgPrefixSize > r.limit {
		m.Answer, m.Truncated = nil, true
		err = r.sign(m, code, &dns.TSIGOption{RequestMAC: r.signature.MAC})
	}
	if err != nil {
		s.logUnpackable(m, err)
		return
	}
	m.WriteTo(w)
}

func headerCode(code Code) Code {
	if code.IsAboutSignature() {
		return NotAuthoritative
	}
	return code
}

// sign packs a response with its signature. It leaves the new MAC in the options,
// for the message that follows.
func (r signedRequest) sign(m *dns.Msg, code Code, options *dns.TSIGOption) error {
	m.Pseudo = []dns.RR{responseSignature(r.signature, code)}
	if err := m.Pack(); err != nil {
		return err
	}
	return dns.TSIGSign(m, signer{r.key}, options)
}

// messageLayout is what the library does not tell about a message.
type messageLayout struct {
	// dataSizes has the size of the data of each record in the answer and then in
	// the authority section, which are the prerequisites and steps of an update.
	// The library gives a record without data the zero value of its type, which
	// can also be real data.
	dataSizes []int
	// signatureIsLast is false if there is a record after the signature, which
	// it would not cover.
	signatureIsLast bool
}

// inspectLayout reads a message that checkNames has accepted.
func inspectLayout(message []byte) messageLayout {
	r := rawReader{message: message, offset: 4}
	questions, answers, authorities, additional := r.number(2), r.number(2), r.number(2), r.number(2)
	for range questions {
		r.name()
		r.skip(4)
	}
	var layout messageLayout
	for range answers + authorities {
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
