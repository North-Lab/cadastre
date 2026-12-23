package benchmark

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/load"
)

// referenceList names the file with the blocklist, and makes this binary the reference.
const referenceList = "CADASTRE_BENCHMARK_REFERENCE_LIST"

// reference is a process that does the least that a DNS server with a blocklist can
// do, with none of Cadastre's code. What it costs shows how fast the machine is.
type reference struct {
	command   *exec.Cmd
	address   string
	questions []load.Question
}

func startReference(t *testing.T, n *node) *reference {
	t.Helper()
	path := n.Config.Path("reference.list")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	to := bufio.NewWriter(file)
	writeList(to, 0)
	if err := to.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	r := &reference{command: exec.Command(os.Args[0])}
	r.command.Env = append(os.Environ(), referenceList+"="+path)
	r.command.Stderr = os.Stderr
	stdout, err := r.command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.command.Process.Kill()
		r.command.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the reference did not start: %v", err)
	}
	r.address = strings.TrimSpace(line)
	// As many names are blocked as in the questions for the node.
	for i := range len(n.questions) - blockedNames {
		r.questions = append(r.questions, n.question(publicName(i), publicAddress))
	}
	for i := range blockedNames {
		r.questions = append(r.questions, n.question(blockedName(i, 0)+".", zeroAddress))
	}
	return r
}

func (r *reference) pid() int { return r.command.Process.Pid }

func serveReference(list string) error {
	content, err := os.ReadFile(list)
	if err != nil {
		return err
	}
	blocked := map[string]bool{}
	for line := range strings.Lines(string(content)) {
		_, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		blocked[strings.ToLower(name)+"."] = true
	}
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	fmt.Println(socket.LocalAddr())
	buffer := make([]byte, 4096)
	for {
		size, from, err := socket.ReadFrom(buffer)
		if err != nil {
			return err
		}
		var m dnsmessage.Message
		if err := m.Unpack(buffer[:size]); err != nil {
			return err
		}
		answer := publicAddress
		if name := m.Questions[0].Name; blocked[name.String()] {
			answer = zeroAddress
		}
		m.Response = true
		m.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: m.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.AResource{A: answer.As4()},
		}}
		packet, err := m.Pack()
		if err != nil {
			return err
		}
		if _, err := socket.WriteTo(packet, from); err != nil {
			return err
		}
	}
}
