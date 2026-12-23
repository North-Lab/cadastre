package replay

import (
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

var blockedMailbox = func() wire.Mailbox {
	mailbox, err := wire.ParseMailbox(filtering.BlockedMailbox)
	if err != nil {
		panic(err)
	}
	return mailbox
}()

// publicAddress stands for any public address that can be another one tomorrow.
const publicAddress = "(public-address)"

// answer is what one server said to one question, or err if it said nothing.
type answer struct {
	err           error
	code          wire.Code
	authoritative bool
	// ownValues is whether the values come from a zone that the server holds.
	ownValues bool
	blocked   bool
	values    []value
	aliases   []wire.Name
	// ownAliases are those of the aliases, from the first one, that CNAMEs in the
	// server's zones point to.
	ownAliases []wire.Name
	// target is set if this is what the server said about the target of an alias.
	target wire.Name
}

// value is a record's data, written so that two values are the same if they
// mean the same.
type value struct {
	text string
	// steady is text without what changes all the time at a content network.
	steady          string
	hasLocalAddress bool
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
	if a.authoritative {
		// Behind a CNAME, the server says only that the first CNAME comes from its zone.
		a.ownValues = len(a.aliases) == 0
		a.ownAliases = a.aliases[:min(1, len(a.aliases))]
	}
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
	v := value{
		text:            escapeComment(data.Canonical()),
		steady:          escapeComment(data.WithoutChangingParameters(addresses.IsLocal).Canonical()),
		hasLocalAddress: slices.ContainsFunc(data.Hints(), addresses.IsLocal),
	}
	if address, ok := data.Address(); ok {
		if v.hasLocalAddress = addresses.IsLocal(address); !v.hasLocalAddress {
			v.steady = publicAddress
		}
	}
	return v
}

func (a answer) hasLocalAddress() bool {
	return slices.ContainsFunc(a.values, func(v value) bool { return v.hasLocalAddress })
}

// isLocal reports whether the values come from a zone that the server holds, or
// have an address that only means something inside a network.
func (a answer) isLocal() bool { return a.ownValues || a.hasLocalAddress() }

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
	if a.target != "" {
		about := a
		about.target = ""
		return a.target.ZoneFileText() + ": " + about.String()
	}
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

// lasting is String without what can change by itself between two runs. The CNAMEs
// of a zone do not, so they are there when the values behind them are not its own.
func (a answer) lasting() string {
	if a.ownValues || a.err != nil || len(a.values) == 0 {
		return a.String()
	}
	text := strings.Join(a.steady(), ", ")
	if len(a.ownAliases) > 0 {
		text += escapeComment(" behind " + joinNames(a.ownAliases))
	}
	return text
}

// sides has the causes of a difference that is about one server or both.
type sides struct{ onlyOld, onlyNew, both Cause }

func (s sides) of(old, new bool) Cause {
	switch {
	case old && new:
		return s.both
	case old:
		return s.onlyOld
	case new:
		return s.onlyNew
	default:
		return same
	}
}

var (
	noAnswer       = sides{onlyOld: NoAnswerFromOld, onlyNew: NoAnswerFromNew, both: NoAnswerFromBoth}
	failed         = sides{onlyOld: ErrorFromOld, onlyNew: ErrorFromNew, both: ErrorFromBoth}
	blocked        = sides{onlyOld: BlockedByOld, onlyNew: BlockedByNew, both: BlockedDifferently}
	missingName    = sides{onlyOld: MissingNameOnOld, onlyNew: MissingNameOnNew, both: same}
	missingRecords = sides{onlyOld: MissingRecordsOnOld, onlyNew: MissingRecordsOnNew, both: same}
)

// compare returns the most telling cause of a difference, or same.
func compare(old, new answer) Cause {
	if cause := noAnswer.of(old.err != nil, new.err != nil); cause != same {
		return cause
	}
	if cause := failed.of(old.isError(), new.isError()); cause != same && !old.blocked && !new.blocked {
		return cause
	}
	if old.code == new.code && slices.Equal(old.texts(), new.texts()) {
		if slices.Equal(old.aliases, new.aliases) || len(old.values) == 0 {
			return same
		}
		return otherAliases
	}
	if cause := blocked.of(old.blocked, new.blocked); cause != same {
		return cause
	}
	if cause := missingName.of(old.code == wire.NameError, new.code == wire.NameError); cause != same {
		return cause
	}
	if cause := missingRecords.of(len(old.values) == 0, len(new.values) == 0); cause != same {
		return cause
	}
	if old.isLocal() || new.isLocal() || old.hasOtherOwnAlias(new) {
		return DifferentLocalAnswer
	}
	if slices.Equal(old.steady(), new.steady()) {
		return rotatingAddresses
	}
	return DifferentAnswer
}

// hasOtherOwnAlias reports whether both servers have a CNAME in a zone of their own
// at the same place of the chain, but with different targets.
func (a answer) hasOtherOwnAlias(other answer) bool {
	both := min(len(a.ownAliases), len(other.ownAliases))
	return !slices.Equal(a.ownAliases[:both], other.ownAliases[:both])
}

func joinNames(names []wire.Name) string {
	texts := make([]string, len(names))
	for i, name := range names {
		texts[i] = name.ZoneFileText()
	}
	return strings.Join(texts, ", ")
}
