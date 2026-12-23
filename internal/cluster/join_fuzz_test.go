package cluster

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/fuzztest"
	"github.com/North-Lab/cadastre/internal/link"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/sealed"
)

// These stand for a good token and its proof in an input, because both are others in
// every run. No input can have them in any other way. They have the same length as the
// real ones, or the length that a message says it has would be wrong.
var (
	goodToken = "GOODTOKEN" + strings.Repeat("_", 84)
	goodProof = "GOODPROOF" + strings.Repeat("_", 155)
)

func joinMessage(path, body string) string {
	return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)
}

// joinTarget is a node that strangers send messages to.
type joinTarget struct {
	node         *Node
	secrets      *sealed.Box
	errors       *fuzztest.Errors
	fingerprint  string
	token, proof string
	// inMemory gives connections to the node's own server.
	inMemory memoryListener
}

// memoryListener hands over connections that no network and no TLS slow down.
type memoryListener chan net.Conn

func (l memoryListener) Accept() (net.Conn, error) {
	if connection, ok := <-l; ok {
		return connection, nil
	}
	return nil, net.ErrClosed
}

func (memoryListener) Close() error   { return nil }
func (memoryListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

// strangerConn is the node's end of a connection whose other end has sent everything
// and closed its half.
type strangerConn struct {
	from    *bytes.Reader
	mu      sync.Mutex
	answers bytes.Buffer
	ended   bool
	// done is closed once the node has said that it sends nothing more.
	done chan struct{}
}

func (c *strangerConn) Read(p []byte) (int, error) { return c.from.Read(p) }

func (c *strangerConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return 0, net.ErrClosed
	}
	return c.answers.Write(p)
}

// CloseWrite is what Go's server calls before it waits half a second for the other
// end to read an answer to a request that is too large.
func (c *strangerConn) CloseWrite() error { return c.Close() }

func (c *strangerConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ended {
		c.ended = true
		close(c.done)
	}
	return nil
}

func (*strangerConn) LocalAddr() net.Addr              { return memoryListener(nil).Addr() }
func (*strangerConn) RemoteAddr() net.Addr             { return memoryListener(nil).Addr() }
func (*strangerConn) SetDeadline(time.Time) error      { return nil }
func (*strangerConn) SetReadDeadline(time.Time) error  { return nil }
func (*strangerConn) SetWriteDeadline(time.Time) error { return nil }

func startJoinTarget(f *testing.F) *joinTarget {
	f.Helper()
	secrets, err := sealed.NewBox(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		f.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	target := &joinTarget{secrets: secrets, errors: fuzztest.NewErrors(), inMemory: make(memoryListener)}
	target.node, err = Open(Options{DataDir: f.TempDir(), ID: "node-1", Secrets: secrets, Events: events.NewStream(), Log: target.errors.Log(), Listener: listener})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { target.node.Close() })
	if err := target.node.WaitUntilReady(f.Context()); err != nil {
		f.Fatal(err)
	}
	server := target.node.requestServer()
	go server.Serve(target.inMemory)
	f.Cleanup(func() { close(target.inMemory) })
	target.newToken(f)
	target.fingerprint, err = nodes.FingerprintIn(target.token)
	if err != nil {
		f.Fatal(err)
	}
	return target
}

func (j *joinTarget) newToken(t testing.TB) {
	t.Helper()
	_, value, err := j.node.CreateJoinToken(origin, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	j.token, j.proof = value, j.secrets.Seal(joinProof, []byte(value))
	if len(j.token) != len(goodToken) || len(j.proof) != len(goodProof) {
		t.Fatalf("a token has %d bytes and its proof %d, unlike what stands for them", len(j.token), len(j.proof))
	}
}

func (j *joinTarget) withSecrets(input []byte) []byte {
	stream := bytes.ReplaceAll(input, []byte(goodToken), []byte(j.token))
	return bytes.ReplaceAll(stream, []byte(goodProof), []byte(j.proof))
}

// undoJoin leaves the node as it was before one joined, with a new token.
func (j *joinTarget) undoJoin(t testing.TB, id string) {
	t.Helper()
	if _, err := j.node.removeAsLeader(t.Context(), removalOf(j.node, id)); err != nil {
		t.Fatal(err)
	}
	j.newToken(t)
}

// send returns all that the node answers to what a stranger sends on one connection.
// The handshake of a real one would take most of the time of an input.
func (j *joinTarget) send(stream []byte) []byte {
	connection := &strangerConn{from: bytes.NewReader(stream), done: make(chan struct{})}
	j.inMemory <- connection
	<-connection.done
	return connection.answers.Bytes()
}

// sendOverTheLink does the same on a real connection.
func (j *joinTarget) sendOverTheLink(t testing.TB, stream []byte) []byte {
	t.Helper()
	connection, err := link.DialToJoin(t.Context(), j.node.link.Address(), j.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	// The node may stop reading, and end the connection, before it has everything.
	connection.Write(stream)
	connection.(interface{ CloseWrite() error }).CloseWrite()
	answers, _ := io.ReadAll(connection)
	return answers
}

// joinAnswersIn returns the answers that let a node in.
func joinAnswersIn(t testing.TB, answers []byte) (joined []joinAnswer) {
	t.Helper()
	for from := bufio.NewReader(bytes.NewReader(answers)); ; {
		response, err := http.ReadResponse(from, nil)
		if err != nil {
			return joined
		}
		var answer joinAnswer
		if response.StatusCode == http.StatusOK {
			if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
				t.Errorf("the node answers 200 without a roster: %v", err)
			}
			joined = append(joined, answer)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
}

func FuzzJoinRequest(f *testing.F) {
	good := fmt.Sprintf(`{"token":%q,"node_id":"node-2","proof":%q}`, goodToken, goodProof)
	for _, body := range []string{
		good, good + " ", good + good, "", "{}", "null", "[]", `{"token":1}`,
		strings.Replace(good, goodToken, "cadastre_join_"+strings.Repeat("A", 26)+"_"+strings.Repeat("A", 52), 1),
		strings.Replace(good, goodProof, "AAAA", 1), strings.Replace(good, goodProof, "", 1),
		strings.Replace(good, "node-2", "node-1", 1), strings.Replace(good, "node-2", "../x", 1), strings.Replace(good, "node-2", "", 1),
		strings.Replace(good, "}", `,"future":true}`, 1), strings.Replace(good, "node-2", strings.Repeat("n", maxJoinRequest), 1),
		strings.Repeat("[", maxJoinRequest-1),
	} {
		f.Add([]byte(joinMessage(joinPath, body)))
	}
	for _, path := range []string{changePath, attendPath, removePath, committedPath, pingPath, "/", "*", "http://x/join"} {
		f.Add([]byte(joinMessage(path, good)))
		f.Add([]byte(joinMessage(path, "{}")))
	}
	f.Add([]byte(joinMessage(joinPath, good) + joinMessage(joinPath, strings.Replace(good, "node-2", "node-3", 1))))
	f.Add([]byte("POST /join HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" + fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(good), good)))
	f.Add([]byte("POST /join HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n" + good))
	f.Add([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))
	f.Add([]byte("GET /join HTTP/1.0\r\n\r\n"))

	target := startJoinTarget(f)
	for _, send := range []func([]byte) []byte{target.send, func(stream []byte) []byte { return target.sendOverTheLink(f, stream) }} {
		if answers := joinAnswersIn(f, send(target.withSecrets([]byte(joinMessage(joinPath, good))))); len(answers) != 1 {
			f.Fatal("the good request does not work, so the fuzzer would check little")
		}
		target.undoJoin(f, "node-2")
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		fuzztest.EndIfHung(t)
		node := target.node
		rosterBefore, tokensBefore, indexBefore := node.state.nodes.Roster(), node.state.nodes.JoinTokens(time.Now()), node.raft.LastIndex()
		answers := target.send(target.withSecrets(input))
		target.errors.Check(t)

		joined := joinAnswersIn(t, answers)
		roster, tokens := node.state.nodes.Roster(), node.state.nodes.JoinTokens(time.Now())
		added := slices.DeleteFunc(slices.Clone(roster.Nodes), func(n nodes.Node) bool { return slices.Contains(rosterBefore.Nodes, n) })
		switch {
		case !bytes.Contains(input, []byte(goodToken)) || !bytes.Contains(input, []byte(goodProof)):
			if after := node.raft.LastIndex(); after != indexBefore || len(added) > 0 || len(joined) > 0 || !slices.Equal(tokens, tokensBefore) {
				t.Errorf("without a good token the log goes from %d to %d, %+v join, and the tokens become %+v", indexBefore, after, added, tokens)
			}
			if bytes.Contains(answers, []byte(`"sealed_key"`)) {
				t.Error("a stranger gets the key of the cluster")
			}
		case len(added) == 0:
			if len(joined) > 0 || !slices.Equal(tokens, tokensBefore) {
				t.Errorf("nobody joined, but %d answers say so, and the tokens become %+v", len(joined), tokens)
			}
		default:
			if len(added) != 1 || len(tokens) != len(tokensBefore)-1 || len(joined) > 1 {
				t.Errorf("one token lets %+v in, with %d answers, and leaves %+v", added, len(joined), tokens)
			}
			if err := nodes.CheckID(added[0].ID); err != nil {
				t.Errorf("a node joined: %v", err)
			}
			if len(joined) == 1 && joined[0].Roster.Self != added[0].Number {
				t.Errorf("the node is number %d, and is told %d", added[0].Number, joined[0].Roster.Self)
			}
			for _, node := range added {
				target.undoJoin(t, node.ID)
			}
		}
		if err := node.state.unreadable(); err != nil {
			t.Fatal(err)
		}
	})
}
