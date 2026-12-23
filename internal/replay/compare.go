package replay

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

var (
	sharedAddresses = netip.MustParsePrefix("100.64.0.0/10")
	blockedMailbox  = func() wire.Mailbox {
		mailbox, err := wire.ParseMailbox(filtering.BlockedMailbox)
		if err != nil {
			panic(err)
		}
		return mailbox
	}()
)

// answer is what one server said to one question, or err if it said nothing.
type answer struct {
	err           error
	code          wire.Code
	authoritative bool
	blocked       bool
	values        []value
	aliases       []wire.Name
}

// value is a record's data, written so that two values are the same if they
// mean the same.
type value struct {
	text string
	// steady is text without what changes all the time at a content network.
	steady    string
	addresses []netip.Addr
}

func answerOf(q Question, response wire.Response, err error) answer {
	if err != nil {
		return answer{err: err}
	}
	a := answer{code: response.Code, authoritative: response.Authoritative}
	for _, r := range response.Answer {
		switch r.Data.Type() {
		case q.Type:
			a.values = append(a.values, valueOf(r.Data))
		case wire.TypeCNAME:
			a.aliases = append(a.aliases, r.Data.Target().Key())
		}
	}
	slices.SortFunc(a.values, func(x, y value) int { return strings.Compare(x.text, y.text) })
	a.values = slices.CompactFunc(a.values, func(x, y value) bool { return x.text == y.text })
	a.blocked = response.Blocked || isBlocked(q, response)
	return a
}

// isBlocked recognises a blocked answer without an extended error: an address of
// zeros, Cadastre's made-up SOA, or Technitium's report in a TXT record. In an
// authoritative answer they are what someone wrote.
func isBlocked(q Question, response wire.Response) bool {
	if response.Authoritative {
		return false
	}
	return slices.ContainsFunc(response.Answer, func(r wire.Record) bool {
		if address, ok := r.Data.Address(); ok {
			return address.IsUnspecified()
		}
		return r.Data.Type() == wire.TypeTXT && strings.HasPrefix(r.Data.Text(), "source=block") && strings.Contains(r.Data.Text(), "; domain=")
	}) || slices.ContainsFunc(response.Authority, func(r wire.Record) bool {
		soa, ok := r.Data.SOA()
		return ok && soa.Mailbox == blockedMailbox && r.Name.Key() == q.Name && soa.PrimaryServer.Key() == q.Name
	})
}

func valueOf(data wire.Data) value {
	if soa, ok := data.SOA(); ok {
		// Each server counts the versions of a zone by itself.
		text := fmt.Sprintf("%s %s (serial) %d %d %d %d", soa.PrimaryServer.Key().ZoneFileText(), strings.ToLower(soa.Mailbox.ZoneFileText()), soa.Refresh, soa.Retry, soa.Expire, soa.NegativeTTL)
		return value{text: text, steady: text}
	}
	v := value{text: escapeComment(data.Canonical())}
	v.steady = v.text
	if address, ok := data.Address(); ok {
		v.addresses, v.steady = []netip.Addr{address}, ""
	}
	if t := data.Type(); t == wire.TypeHTTPS || t == wire.TypeSVCB {
		v.steady, v.addresses = withoutHints(v.text)
	}
	return v
}

// withoutHints leaves out the parameters of a service that change like
// addresses do: the hints, and the keys for an encrypted hello.
func withoutHints(text string) (steady string, hints []netip.Addr) {
	var kept []string
	for field := range strings.FieldsSeq(text) {
		key, list, _ := strings.Cut(field, "=")
		switch key {
		case "ech":
		case "ipv4hint", "ipv6hint":
			for hint := range strings.SplitSeq(strings.Trim(list, `"`), ",") {
				if address, err := netip.ParseAddr(hint); err == nil {
					hints = append(hints, address)
				}
			}
		default:
			kept = append(kept, field)
		}
	}
	return strings.Join(kept, " "), hints
}

// isLocal reports whether the values come from a zone that the server holds, or
// have an address that only means something inside a network. Behind a CNAME, the
// server says only that the CNAME comes from its zone.
func (a answer) isLocal() bool {
	return a.authoritative && len(a.aliases) == 0 || slices.ContainsFunc(a.values, func(v value) bool {
		return slices.ContainsFunc(v.addresses, func(address netip.Addr) bool {
			return address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || sharedAddresses.Contains(address)
		})
	})
}

func (a answer) isError() bool { return a.code != wire.Success && a.code != wire.NameError }

func (a answer) texts() []string {
	texts := make([]string, len(a.values))
	for i, v := range a.values {
		texts[i] = v.text
	}
	return texts
}

func (a answer) steady() []string {
	texts := make([]string, len(a.values))
	for i, v := range a.values {
		texts[i] = v.steady
	}
	slices.Sort(texts)
	return slices.Compact(texts)
}

func (a answer) String() string {
	switch {
	case a.err != nil:
		return fmt.Sprintf("no answer (%v)", a.err)
	case a.code != wire.Success:
		return a.code.String()
	case len(a.values) == 0:
		return "no records"
	default:
		return strings.Join(a.texts(), ", ")
	}
}

// compare returns the most telling cause of a difference, or same.
func compare(old, new answer) Cause {
	either := func(ofOld, ofNew bool, onlyOld, onlyNew, both Cause) Cause {
		switch {
		case ofOld && ofNew:
			return both
		case ofOld:
			return onlyOld
		case ofNew:
			return onlyNew
		}
		return same
	}
	if cause := either(old.err != nil, new.err != nil, NoAnswerFromOld, NoAnswerFromNew, NoAnswerFromBoth); cause != same {
		return cause
	}
	if cause := either(old.isError(), new.isError(), ErrorFromOld, ErrorFromNew, ErrorFromBoth); cause != same && !old.blocked && !new.blocked {
		return cause
	}
	if old.code == new.code && slices.Equal(old.texts(), new.texts()) {
		if slices.Equal(old.aliases, new.aliases) || len(old.values) == 0 {
			return same
		}
		return otherAliases
	}
	for _, cause := range []Cause{
		either(old.blocked, new.blocked, BlockedByOld, BlockedByNew, BlockedDifferently),
		either(old.code == wire.NameError, new.code == wire.NameError, MissingNameOnOld, MissingNameOnNew, same),
		either(len(old.values) == 0, len(new.values) == 0, MissingRecordsOnOld, MissingRecordsOnNew, same),
	} {
		if cause != same {
			return cause
		}
	}
	switch {
	case old.isLocal() || new.isLocal() || old.hasOtherLocalAlias(new):
		return DifferentLocalAnswer
	case slices.Equal(old.steady(), new.steady()):
		return rotatingAddresses
	default:
		return DifferentAnswer
	}
}

// hasOtherLocalAlias reports whether both servers have the name as a CNAME in a
// zone of their own, but with different targets.
func (a answer) hasOtherLocalAlias(other answer) bool {
	return a.authoritative && other.authoritative && len(a.aliases) > 0 && len(other.aliases) > 0 && a.aliases[0] != other.aliases[0]
}
