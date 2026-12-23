package wire_test

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/wire/wiretest"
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
		if len(m) <= wire.UDPQuerySize {
			f.Add(m)
		}
	}
	node, err := startUDPNode(handlers(f))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { node.stop() })

	f.Fuzz(func(t *testing.T, message []byte) {
		fuzztest.EndIfHung(t)
		message = message[:min(len(message), wire.UDPQuerySize)]
		answer, silent := node.ask(t, message)
		switch {
		case t.Failed():
		case silent:
			if !mayBeSilent(message) {
				t.Errorf("nothing explains why this has no answer: %x", message)
			}
		default:
			checkAnswer(t, message, answer)
			if limit := udpLimit(message); len(answer) > limit {
				t.Errorf("the answer has %d bytes, and the client takes %d", len(answer), limit)
			}
		}
	})
}

// udpNode is a node with one client, which sends one message at a time.
type udpNode struct {
	handlers wire.Handlers
	*udpSockets
}

type udpSockets struct {
	listener *wire.Listener
	client   net.Conn
	errs     *fuzztest.Errors
	answers  chan []byte
	silent   chan struct{}
	stopped  chan struct{}
}

func startUDPNode(handlers wire.Handlers) (*udpNode, error) {
	n := &udpNode{handlers: handlers}
	return n, n.start()
}

func (n *udpNode) start() error {
	listener, err := wire.Listen(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		return err
	}
	client, err := net.Dial("udp", listener.Addr())
	if err != nil {
		listener.Close()
		return err
	}
	s := &udpSockets{listener, client, fuzztest.NewErrors(), make(chan []byte), make(chan struct{}), make(chan struct{})}
	n.udpSockets = s
	go wire.ServeUDPForTest(listener.UDP(), n.handlers, s.errs.Log(), func() {
		select {
		case s.silent <- struct{}{}:
		case <-s.stopped:
		}
	})
	go func() {
		buffer := make([]byte, 1<<16)
		for {
			n, err := client.Read(buffer)
			if err != nil {
				return
			}
			select {
			case s.answers <- bytes.Clone(buffer[:n]):
			case <-s.stopped:
				return
			}
		}
	}()
	return nil
}

func (s *udpSockets) stop() {
	close(s.stopped)
	s.client.Close()
	s.listener.Close()
}

// ask returns the answer to a message, or that the node means to give none. After a
// failure it starts the node again: an answer or error of this message that is still on
// its way would otherwise count for the next one.
func (n *udpNode) ask(t testing.TB, message []byte) (answer []byte, silent bool) {
	t.Helper()
	if _, err := n.client.Write(message); err != nil {
		t.Errorf("the message cannot be sent: %v", err)
	}
	select {
	case answer = <-n.answers:
	case <-n.silent:
		silent = true
	case <-n.errs.Logged:
	case <-time.After(5 * time.Second):
		t.Error("there is no answer")
	}
	n.errs.Check(t)
	if t.Failed() {
		n.stop()
		if err := n.start(); err != nil {
			panic(err)
		}
	}
	return answer, silent
}

type failures struct {
	testing.TB
	count int
}

func (*failures) Helper()                 {}
func (f *failures) Error(...any)          { f.count++ }
func (f *failures) Errorf(string, ...any) { f.count++ }
func (f *failures) Failed() bool          { return f.count > 0 }

func TestFailureOfOneMessageDoesNotCountForTheNext(t *testing.T) {
	t.Parallel()
	node, err := startUDPNode(wire.Handlers{Query: func(q wire.Query) wire.Response {
		if q.Name == "good." {
			return wire.Response{}
		}
		tooLong := wire.Name(strings.Repeat("a", 64) + ".")
		return wire.Response{Answer: []wire.Record{{Name: tooLong, Data: wire.Alias("b.")}}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { node.stop() }()
	good := wire.PackQuery(wire.Query{Name: "good.", Type: wire.TypeA})
	for range 50 {
		var bad failures
		if node.ask(&bad, wire.PackQuery(wire.Query{Name: "bad.", Type: wire.TypeA})); bad.count == 0 {
			t.Fatal("a response that cannot be packed is no failure")
		}
		for range 2 {
			var next failures
			answer, _ := node.ask(&next, good)
			if err := isAnswerTo(good, answer); next.count > 0 || err != nil {
				t.Fatalf("the next message has %d failures, and its answer: %v", next.count, err)
			}
		}
	}
}

// mayBeSilent reports whether a node may leave a message without an answer: an answer
// to a response could go on forever, and without a question there is nothing to say.
func mayBeSilent(message []byte) bool {
	var p dnsmessage.Parser
	header, err := p.Start(message)
	if err != nil || header.Response {
		return true
	}
	questions, err := p.AllQuestions()
	return err != nil || pointsForwards(message, len(questions))
}

// pointsForwards reports whether the name of a question has a pointer that does not go
// back. RFC 1035, section 4.1.4, has none of those, but dnsmessage reads them.
func pointsForwards(message []byte, questions int) bool {
	next := 12
	for range questions {
		at, end := next, 0
		for message[at] != 0 {
			if message[at] < 64 {
				at += 1 + int(message[at])
				continue
			}
			target := int(message[at]&0x3F)<<8 | int(message[at+1])
			if target >= at {
				return true
			}
			end = cmp.Or(end, at+2)
			at = target
		}
		next = cmp.Or(end, at+1) + 4
	}
	return false
}

func TestOnlyAResponseOrAnUnreadableQuestionMayBeSilent(t *testing.T) {
	t.Parallel()
	query := wire.PackQuery(wire.Query{Name: "www.example.", Type: wire.TypeA})
	response := bytes.Clone(query)
	response[2] |= 0x80
	for name, test := range map[string]struct {
		message []byte
		may     bool
	}{
		"query": {query, false}, "mistake after the question": {query[:len(query)-1], false},
		"pointer back":     {[]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xC0, 6, 0, 1, 0, 1}, false},
		"pointer forwards": {[]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xC0, 14, 0, 0, 1, 0, 1}, true},
		"response":         {response, true}, "half a header": {query[:11], true}, "half a question": {query[:15], true},
	} {
		if mayBeSilent(test.message) != test.may {
			t.Errorf("%s: want %t", name, test.may)
		}
	}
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
		// The pickiest answers choose first, and those that need an answer are chosen first.
		slices.SortStableFunc(answers, func(a, b []byte) int { return cmp.Compare(fitsMore(a), fitsMore(b)) })
		slices.SortStableFunc(queries, func(a, b []byte) int {
			switch mayA, mayB := mayBeSilent(a), mayBeSilent(b); {
			case mayA == mayB:
				return 0
			case mayB:
				return -1
			}
			return 1
		})
		for _, answer := range answers {
			i := slices.IndexFunc(queries, func(q []byte) bool { return isAnswerTo(q, answer) == nil })
			if i < 0 {
				t.Errorf("the answer %x belongs to no query", answer)
				continue
			}
			checkAnswer(t, queries[i], answer)
			queries = slices.Delete(queries, i, i+1)
		}
		for _, q := range queries {
			if !mayBeSilent(q) {
				t.Errorf("nothing explains why this has no answer: %x", q)
			}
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
	sent, _ := wire.ReadMessage(query)
	asked := wire.Query{Name: wire.Name(questions[0].Name.String()), Type: wire.Type(questions[0].Type), DNSSEC: sent.DNSSEC}
	if err := wiretest.CheckAnswer(asked, m.Answer); err != nil {
		fail(err)
	}
}

// fitsMore is higher for an answer that isAnswerTo takes for more queries.
func fitsMore(answer []byte) int {
	switch header, questions, _ := walk(answer); {
	case len(questions) > 0:
		return 0
	case header.RCode != dnsmessage.RCodeFormatError:
		return 1
	}
	return 2
}
