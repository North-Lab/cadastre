package wire_test

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/wire"
)

const minUDPSize = 512

// exampleQueries are packets that reach every kind of answer, and those of other tests.
func exampleQueries() [][]byte {
	var queries [][]byte
	ask := func(name wire.Name, recordType wire.Type) {
		queries = append(queries, wire.PackQuery(wire.Query{Name: name, Type: recordType, DNSSEC: len(queries)%2 == 0}))
	}
	for _, name := range []wire.Name{
		"a.home.example.", "HOME.example.", "absent.home.example.", "x.wild.home.example.", "alias.home.example.", "loop.home.example.",
		"out.home.example.", "x.deeper.home.example.", "www.below.home.example.", "below.home.example.", "large.home.example.",
		"www.over.example.", "absent.over.example.", "1.2.0.192.in-addr.arpa.", "bad.example.", "zero.example.", "xno.example.", "yes.example.", ".",
	} {
		ask(name, wire.TypeA)
		ask(name, wire.TypeANY)
	}
	for _, recordType := range wire.StoredTypes() {
		ask(wire.Name(recordType.String()+".home.example."), recordType)
	}
	ask("below.home.example.", wire.TypeDS)
	ask("home.example.", wire.TypeSOA)
	ask("home.example.", wire.TypeAXFR)
	ask("www.example.", 64999)
	otherKey := updateKey
	otherKey.Secret = []byte("another")
	queries = append(queries,
		wire.PackUpdate("home.example.", "", nil), wire.PackUpdate("home.example.", keyName, &updateKey),
		wire.PackUpdate("home.example.", keyName, &otherKey), wire.PackUpdate("home.example.", "other.", &updateKey))
	return append(queries, wire.MessagesOfTests()...)
}

func FuzzMessageOverUDP(f *testing.F) {
	for _, m := range exampleQueries() {
		f.Add(m)
	}
	listener, err := wire.Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(listener.Close)
	errs := fuzztest.NewErrors()
	silent := make(chan struct{}, 1)
	go wire.ServeForTest(listener.UDP(), handlers(f), errs.Log(), func() { silent <- struct{}{} })
	client, err := net.Dial("udp", listener.Addr())
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { client.Close() })
	answers := make(chan []byte)
	go func() {
		buffer := make([]byte, 1<<16)
		for {
			n, err := client.Read(buffer)
			if err != nil {
				return
			}
			answers <- bytes.Clone(buffer[:n])
		}
	}()

	f.Fuzz(func(t *testing.T, message []byte) {
		fuzztest.EndIfHung(t)
		message = message[:min(len(message), wire.UDPQuerySize)]
		if _, err := client.Write(message); err != nil {
			t.Fatal(err)
		}
		select {
		case answer := <-answers:
			checkAnswer(t, message, answer)
			if limit := udpLimit(message); len(answer) > limit {
				t.Errorf("the answer has %d bytes, and the client takes %d", len(answer), limit)
			}
		case <-silent:
		case <-errs.Logged:
		case <-time.After(5 * time.Second):
			t.Error("there is no answer")
		}
		errs.Check(t)
	})
}

func udpLimit(query []byte) int {
	m, err := wire.ReadMessage(query)
	if err != nil {
		return minUDPSize
	}
	return max(minUDPSize, m.UDPSize)
}

func FuzzStreamOverTCP(f *testing.F) {
	var all []byte
	for _, m := range exampleQueries() {
		f.Add(frame(m))
		all = append(all, frame(m)...)
	}
	f.Add(all)
	f.Add(all[:len(all)-1])
	f.Add([]byte{0, 0, 0, 1, 0, 0})
	f.Add(make([]byte, 2*maxQueries+2))
	errs, node := fuzztest.NewErrors(), handlers(f)

	f.Fuzz(func(t *testing.T, stream []byte) {
		fuzztest.EndIfHung(t)
		var queries [][]byte
		for rest := bytes.NewReader(stream); len(queries) < maxQueries; {
			q, err := readFrame(rest)
			if err != nil {
				break
			}
			queries = append(queries, q)
		}
		answers, silent := overTCP(t, node, errs.Log(), stream)
		errs.Check(t)
		if len(answers)+silent != len(queries) {
			t.Errorf("%d queries got %d answers, and %d were left without one", len(queries), len(answers), silent)
		}
		// One without a question could belong to any query with its ID.
		slices.SortStableFunc(answers, func(a, b []byte) int { return cmp.Compare(questionCount(b), questionCount(a)) })
		for _, answer := range answers {
			i := slices.IndexFunc(queries, func(q []byte) bool { return isAnswerTo(q, answer) == nil })
			if i < 0 {
				t.Errorf("the answer %x belongs to no query", answer)
				continue
			}
			checkAnswer(t, queries[i], answer)
			queries = slices.Delete(queries, i, i+1)
		}
	})
}

// isAnswerTo compares what a client compares before it takes an answer.
func isAnswerTo(query, answer []byte) error {
	if len(query) < 12 || len(answer) < 12 {
		return errors.New("one of them has no header")
	}
	if !bytes.Equal(query[:2], answer[:2]) {
		return errors.New("it has another ID")
	}
	const opcode = 0x78
	if answer[2]&0x80 == 0 || answer[2]&opcode != query[2]&opcode {
		return errors.New("it is not a response of the same kind")
	}
	header, questions, err := walk(answer)
	if err != nil {
		return err
	}
	_, asked, _ := walk(query)
	if len(questions) == 0 && (header.RCode == dnsmessage.RCodeFormatError || len(asked) != 1) {
		return nil
	}
	if !slices.Equal(asked, questions) {
		return fmt.Errorf("it is about %v, and the query about %v", questions, asked)
	}
	return nil
}

// walk reads a message without the library of the server. It returns the questions
// also when there is a mistake after them.
func walk(message []byte) (dnsmessage.Header, []dnsmessage.Question, error) {
	var p dnsmessage.Parser
	header, err := p.Start(message)
	if err != nil {
		return header, nil, err
	}
	questions, err := p.AllQuestions()
	if err != nil {
		return header, nil, err
	}
	for _, skip := range []func() error{p.SkipAllAnswers, p.SkipAllAuthorities, p.SkipAllAdditionals} {
		if err := skip(); err != nil {
			return header, questions, err
		}
	}
	return header, questions, nil
}

func checkAnswer(t *testing.T, query, answer []byte) {
	t.Helper()
	fail := func(reason any) { t.Errorf("%v\nquery  %x\nanswer %x", reason, query, answer) }
	if err := isAnswerTo(query, answer); err != nil {
		fail(err)
		return
	}
	m, err := wire.ReadMessage(answer)
	if err != nil {
		fail(err)
		return
	}
	if m.Truncated && len(m.Answer)+len(m.Authority) > 0 {
		fail("a truncated answer has records")
	}
	if len(m.Answer) == 0 {
		return
	}
	_, questions, _ := walk(answer)
	if len(questions) != 1 {
		fail("there are records without a question")
		return
	}
	asked := wire.Name(questions[0].Name.String()).Key()
	reached := reachable(asked, m.Answer)
	for _, r := range m.Answer {
		owner, recordType := r.Name.Key(), r.Data.Type()
		switch {
		case recordType == wire.TypeDNAME && slices.ContainsFunc(reached, func(name wire.Name) bool { return isBelow(name, owner) }):
		case !slices.Contains(reached, owner):
			fail(fmt.Sprintf("%s does not lead to the owner %q", asked, owner))
		case recordType != wire.TypeCNAME && recordType != wire.Type(questions[0].Type) && questions[0].Type != dnsmessage.TypeALL:
			fail(fmt.Sprintf("nobody asked for type %s", recordType))
		}
	}
}

// reachable returns a name and those that CNAMEs lead to from there.
func reachable(name wire.Name, records []wire.Record) []wire.Name {
	names := []wire.Name{name}
	for i := 0; i < len(names); i++ {
		for _, r := range records {
			target := r.Data.Target().Key()
			if r.Data.Type() == wire.TypeCNAME && r.Name.Key() == names[i] && !slices.Contains(names, target) {
				names = append(names, target)
			}
		}
	}
	return names
}

func isBelow(name, domain wire.Name) bool {
	labels, ok := name.LabelsBelow(domain)
	return ok && len(labels) > 0
}

func questionCount(message []byte) int {
	_, questions, _ := walk(message)
	return len(questions)
}
