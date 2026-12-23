package test

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const captureHeader = "\ufeffRowNumber,Timestamp,ClientIpAddress,Protocol,ResponseType,ResponseRtt,RCODE,Domain,Type,Class,Answer\r\n"

// capture writes questions, such as "www.example A", as Technitium exports them.
func capture(t *testing.T, questions ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(captureHeader)
	for _, q := range questions {
		name, recordType, _ := strings.Cut(q, " ")
		b.WriteString("1,2026-12-23T10:00:00.0000000Z,192.0.2.77,Udp,Cached,,NoError," + name + "," + recordType + `,IN,"192.0.2.1, ""x"""` + "\r\n")
	}
	return writeFile(t, "queries.csv", b.String())
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type answers map[string]func(harness.UpstreamQuery) *dnsmessage.Message

func questionOf(q harness.UpstreamQuery) string {
	return q.Name() + " " + strings.TrimPrefix(q.Questions[0].Type.String(), "Type")
}

// startServer answers the questions in answers, and NXDOMAIN to any other.
func startServer(t *testing.T, answers answers) *fakeUpstream {
	t.Helper()
	return startUpstream(t, func(q harness.UpstreamQuery) *dnsmessage.Message {
		if answer, ok := answers[questionOf(q)]; ok {
			return answer(q)
		}
		return q.Negative(dnsmessage.RCodeNameError)
	})
}

func replying(records ...dnsmessage.Resource) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Reply(records...) }
}

func code(c dnsmessage.RCode, authorities ...dnsmessage.Resource) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message { return q.Negative(c, authorities...) }
}

func authoritative(answer func(harness.UpstreamQuery) *dnsmessage.Message) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message {
		m := answer(q)
		m.Authoritative = true
		return m
	}
}

// localAlias answers with a CNAME in a zone of the server, and what is behind it.
func localAlias(name, target string, last byte) func(harness.UpstreamQuery) *dnsmessage.Message {
	return authoritative(replying(cname(name, 60, target), addressRecord(target, 60, last)))
}

// blockedError adds the extended error that says a name is blocked (RFC 8914).
func blockedError(answer func(harness.UpstreamQuery) *dnsmessage.Message) func(harness.UpstreamQuery) *dnsmessage.Message {
	return func(q harness.UpstreamQuery) *dnsmessage.Message {
		m := answer(q)
		var header dnsmessage.ResourceHeader
		header.Name = dnsmessage.MustNewName(".")
		header.SetEDNS0(1232, dnsmessage.RCodeSuccess, false)
		m.Additionals = append(m.Additionals, dnsmessage.Resource{Header: header, Body: &dnsmessage.OPTResource{
			Options: []dnsmessage.Option{{Code: 15, Data: []byte("\x00\x0fsource=blocked-zone")}},
		}})
		return m
	}
}

func address(name, ip string) dnsmessage.Resource {
	return resource(name, 60, &dnsmessage.AResource{A: [4]byte(net.ParseIP(ip).To4())})
}

func replay(t *testing.T, old, new string, args ...string) harness.Result {
	t.Helper()
	return harness.Run(t, "", append([]string{"replay", "-old", old, "-new", new, "-rate", "1000"}, args...)...)
}

// reported returns the lines of a report that are not comments.
func reported(result harness.Result) []string {
	lines := []string{}
	for line := range strings.Lines(result.Stdout) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}

func requireReport(t *testing.T, result harness.Result, code int, want ...string) {
	t.Helper()
	got := reported(result)
	if result.Code != code || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("exit code %d, want %d; reported\n%s\nwant\n%s\nstdout:\n%s\nstderr:\n%s", result.Code, code,
			strings.Join(got, "\n"), strings.Join(want, "\n"), result.Stdout, result.Stderr)
	}
}

func requireText(t *testing.T, in string, want ...string) {
	t.Helper()
	for _, text := range want {
		if !strings.Contains(in, text) {
			t.Errorf("%q is not in:\n%s", text, in)
		}
	}
}

func TestReplayGroupsDifferencesByCause(t *testing.T) {
	t.Parallel()
	same := replying(addressRecord("same.example.", 60, 1), addressRecord("same.example.", 60, 2))
	old := startServer(t, answers{
		"same.example. A":      same,
		"ads.example. A":       replying(addressRecord("ads.example.", 60, 1)),
		"tracker.example. A":   replying(address("tracker.example.", "0.0.0.0")),
		"nxblocked.example. A": blockedError(code(dnsmessage.RCodeNameError)),
		"both.example. A":      blockedError(code(dnsmessage.RCodeNameError)),
		"txt.example. TXT":     replying(resource("txt.example.", 60, &dnsmessage.TXTResource{TXT: []string{"source=block-list-zone; blockListUrl=https://a.example/; domain=txt.example"}})),
		"gone.int. A":          replying(address("gone.int.", "192.168.1.9")),
		"half.int. AAAA":       code(dnsmessage.RCodeSuccess),
		"half.int. A":          replying(address("half.int.", "192.168.1.9")),
		"broken.example. A":    replying(addressRecord("broken.example.", 60, 1)),
		"errors.example. A":    code(dnsmessage.RCodeRefused),
		"refused.example. A":   code(dnsmessage.RCodeRefused),
		"nas.int. A":           replying(address("nas.int.", "192.168.1.5")),
		"split.example. A":     replying(address("split.example.", "100.100.1.1")),
		"public.int. A":        authoritative(replying(addressRecord("public.int.", 60, 1))),
		"zero.int. A":          authoritative(replying(address("zero.int.", "0.0.0.0"))),
		"servfail.example. A":  code(dnsmessage.RCodeServerFailure),
		"mail.example. MX":     replying(resource("mail.example.", 60, &dnsmessage.MXResource{Pref: 10, MX: dnsmessage.MustNewName("a.example.")})),
	})
	new := startServer(t, answers{
		"same.example. A":      replying(addressRecord("SAME.example.", 5, 2), addressRecord("SAME.example.", 5, 1)),
		"ads.example. A":       replying(address("ads.example.", "0.0.0.0")),
		"tracker.example. A":   replying(addressRecord("tracker.example.", 60, 1)),
		"nxblocked.example. A": replying(addressRecord("nxblocked.example.", 60, 1)),
		"both.example. A":      replying(address("both.example.", "0.0.0.0")),
		"txt.example. TXT":     replying(resource("txt.example.", 60, &dnsmessage.TXTResource{TXT: []string{"v=1"}})),
		"extra.int. A":         replying(address("extra.int.", "192.168.1.8")),
		"half.int. A":          code(dnsmessage.RCodeSuccess),
		"half.int. AAAA":       replying(resource("half.int.", 60, &dnsmessage.AAAAResource{AAAA: [16]byte{0xfd, 15: 1}})),
		"broken.example. A":    code(dnsmessage.RCodeServerFailure),
		"errors.example. A":    code(dnsmessage.RCodeServerFailure),
		"refused.example. A":   code(dnsmessage.RCodeRefused),
		"nas.int. A":           replying(address("nas.int.", "192.168.1.6")),
		"split.example. A":     replying(addressRecord("split.example.", 60, 1)),
		"public.int. A":        replying(addressRecord("public.int.", 60, 2)),
		"zero.int. A":          replying(address("zero.int.", "192.168.1.4")),
		"servfail.example. A":  replying(addressRecord("servfail.example.", 60, 1)),
		"name.internal. A":     replying(address("name.internal.", "192.168.1.3")),
		"mail.example. MX":     replying(resource("mail.example.", 60, &dnsmessage.MXResource{Pref: 20, MX: dnsmessage.MustNewName("a.example.")})),
	})
	file := capture(t, "same.example A", "ads.example A", "ADS.example A", "tracker.example A", "nxblocked.example A", "both.example A", "txt.example TXT",
		"gone.int A", "extra.int A", "half.int A", "half.int AAAA", "broken.example A", "errors.example A", "refused.example A", "nas.int A", "split.example A", "public.int A", "mail.example MX", "absent.example A", "zero.int A", "servfail.example A")
	result := replay(t, old.address, new.address, file)
	requireReport(t, result, 3,
		"blocked-by-old nxblocked.example. A # old: NXDOMAIN; new: 192.0.2.1",
		"blocked-by-old tracker.example. A # old: 0.0.0.0; new: 192.0.2.1",
		`blocked-by-old txt.example. TXT # old: "source=block-list-zone; blockListUrl=https://a.example/; domain=txt.example"; new: "v=1"`,
		"blocked-by-new ads.example. A # old: 192.0.2.1; new: 0.0.0.0",
		"blocked-differently both.example. A # old: NXDOMAIN; new: 0.0.0.0",
		"error-from-old servfail.example. A # old: SERVFAIL; new: 192.0.2.1",
		"error-from-new broken.example. A # old: 192.0.2.1; new: SERVFAIL",
		"error-from-both errors.example. A # old: REFUSED; new: SERVFAIL",
		"error-from-both refused.example. A # old: REFUSED; new: REFUSED",
		"missing-name-on-old extra.int. A # old: NXDOMAIN; new: 192.168.1.8",
		"missing-name-on-old name.internal. A # not captured; old: NXDOMAIN; new: 192.168.1.3",
		"missing-name-on-new gone.int. A # old: 192.168.1.9; new: NXDOMAIN",
		"missing-records-on-old half.int. AAAA # old: no records; new: fd00::1",
		"missing-records-on-new half.int. A # old: 192.168.1.9; new: no records",
		"different-local-answer nas.int. A 192.168.1.5 => 192.168.1.6",
		"different-local-answer public.int. A 192.0.2.1 => (public-address) # old: 192.0.2.1; new: 192.0.2.2",
		"different-local-answer split.example. A 100.100.1.1 => (public-address) # old: 100.100.1.1; new: 192.0.2.1",
		"different-local-answer zero.int. A 0.0.0.0 => 192.168.1.4",
		"different-answer mail.example. MX 10 a.example. => 20 a.example.",
	)
	requireText(t, result.Stdout, "# Captured queries: 21, with 20 different questions\n", "# Questions about special names asked too, not captured: 43\n", "# Same answer: 44\n", "# Not accepted: 19, of which not captured: 1\n", "# Blocked by only the new server: 1\n")
}

func TestReplayPutsExpectedDifferencesApart(t *testing.T) {
	t.Parallel()
	const typeHTTPS = dnsmessage.TypeHTTPS
	service := func(name, hint string, port string) func(harness.UpstreamQuery) *dnsmessage.Message {
		return replying(rawRecord(name, typeHTTPS, 60, "\x00\x01\x00\x00\x03\x00\x02"+port+"\x00\x04\x00\x04"+hint))
	}
	service6 := func(name, hint string) func(harness.UpstreamQuery) *dnsmessage.Message {
		return replying(rawRecord(name, typeHTTPS, 60, "\x00\x01\x00\x00\x06\x00\x10"+hint+strings.Repeat("\x00", 12)+"\x01"))
	}
	encrypted := func(hint, key string) func(harness.UpstreamQuery) *dnsmessage.Message {
		return replying(rawRecord("ech.example.", typeHTTPS, 60, "\x00\x01\x00\x00\x04\x00\x04"+hint+"\x00\x05\x00\x03"+key))
	}
	old := startServer(t, answers{
		"cdn.example. A":       replying(cname("cdn.example.", 60, "a.cdn.example."), addressRecord("a.cdn.example.", 60, 1)),
		"alias.int. A":         authoritative(replying(cname("alias.int.", 60, "nas.int."), address("nas.int.", "192.168.1.5"))),
		"web.example. HTTPS":   service("web.example.", "\xc0\x00\x02\x01", "\x01\xbb"),
		"port.example. HTTPS":  service("port.example.", "\xc0\x00\x02\x01", "\x01\xbb"),
		"local.example. HTTPS": service("local.example.", "\xc0\xa8\x01\x01", "\x01\xbb"),
		"ech.example. HTTPS":   encrypted("\xc0\x00\x02\x01", "abc"),
		"web6.example. HTTPS":  service6("web6.example.", "\x2a\x00\x01"),
		"ula.example. HTTPS":   service6("ula.example.", "\xfd\x00\x01"),
		"int. SOA":             authoritative(replying(soaRecord("int.", 60, 60))),
	})
	flaky := false
	new := startServer(t, answers{
		"cdn.example. A":       replying(cname("cdn.example.", 60, "b.cdn.example."), addressRecord("b.cdn.example.", 60, 2)),
		"alias.int. A":         authoritative(replying(address("alias.int.", "192.168.1.5"))),
		"web.example. HTTPS":   service("web.example.", "\xc0\x00\x02\x02", "\x01\xbb"),
		"port.example. HTTPS":  service("port.example.", "\xc0\x00\x02\x02", "\x01\xbc"),
		"local.example. HTTPS": service("local.example.", "\xc0\xa8\x01\x02", "\x01\xbb"),
		"ech.example. HTTPS":   encrypted("\xc0\x00\x02\x02", "xyz"),
		"web6.example. HTTPS":  service6("web6.example.", "\x2a\x00\x02"),
		"ula.example. HTTPS":   service6("ula.example.", "\xfd\x00\x02"),
		"int. SOA": func(q harness.UpstreamQuery) *dnsmessage.Message {
			soa := soaRecord("int.", 60, 60)
			soa.Body.(*dnsmessage.SOAResource).Serial = 9
			return q.Reply(soa)
		},
		"flaky.example. A": func(q harness.UpstreamQuery) *dnsmessage.Message {
			if flaky = !flaky; flaky {
				return q.Negative(dnsmessage.RCodeServerFailure)
			}
			return q.Negative(dnsmessage.RCodeNameError)
		},
	})
	file := capture(t, "cdn.example A", "alias.int A", "web.example 65", "port.example HTTPS", "local.example HTTPS", "ech.example HTTPS", "web6.example HTTPS", "ula.example HTTPS", "int SOA", "flaky.example A")
	result := replay(t, old.address, new.address, file)
	requireReport(t, result, 3,
		`different-local-answer local.example. HTTPS 1 . port="443" ipv4hint="192.168.1.1" => 1 . port="443" ipv4hint="192.168.1.2"`,
		`different-local-answer ula.example. HTTPS 1 . ipv6hint="fd00:100::1" => 1 . ipv6hint="fd00:200::1"`,
		`different-answer port.example. HTTPS 1 . port="443" => 1 . port="444" # old: 1 . port="443" ipv4hint="192.0.2.1"; new: 1 . port="444" ipv4hint="192.0.2.2"`,
	)
	requireText(t, result.Stdout, "# Same answer: 44\n", "rotating public addresses: 4\n", "through other aliases: 1\n", "gone when asked again: 1\n")
	if strings.Contains(result.Stdout, "cdn.example") {
		t.Errorf("expected differences are listed:\n%s", result.Stdout)
	}
	result = replay(t, old.address, new.address, "-show-expected", capture(t, "cdn.example A", "alias.int A"))
	requireReport(t, result, 0)
	requireText(t, result.Stdout, "cdn.example. A # old: 192.0.2.1 through a.cdn.example.; new: 192.0.2.2 through b.cdn.example.")
}

func TestReplayReportsOnlyDifferencesThatAreNotAccepted(t *testing.T) {
	t.Parallel()
	old := startServer(t, answers{
		"nas.int. A":       replying(address("nas.int.", "192.168.1.5")),
		"tv.int. A":        replying(address("tv.int.", "192.168.1.7")),
		"x.ads.example. A": replying(addressRecord("x.ads.example.", 60, 1)),
		"ads.example. A":   replying(addressRecord("ads.example.", 60, 1)),
		"gone.example. A":  replying(addressRecord("gone.example.", 60, 1)),
	})
	new := startServer(t, answers{
		"nas.int. A":       replying(address("nas.int.", "192.168.1.6")),
		"tv.int. A":        replying(address("tv.int.", "192.168.1.8")),
		"x.ads.example. A": replying(address("x.ads.example.", "0.0.0.0")),
		"ads.example. A":   replying(address("ads.example.", "0.0.0.0")),
	})
	file := capture(t, "nas.int A", "tv.int A", "x.ads.example A", "ads.example A", "gone.example A")
	first := replay(t, old.address, new.address, file)
	if first.Code != 3 || len(reported(first)) != 5 {
		t.Fatalf("%+v", first)
	}
	again := replay(t, old.address, new.address, "-accept", writeFile(t, "accepted", first.Stdout), file)
	requireReport(t, again, 0)
	requireText(t, again.Stdout, "# Accepted: 5\n")

	accepted := writeFile(t, "accepted", `
# The NAS moved.
different-local-answer NAS.int A 192.168.1.5 => 192.168.1.99
different-local-answer tv.int *
blocked-by-new *.ads.example A  # a tracker
missing-name-on-new * *
`)
	requireReport(t, replay(t, old.address, new.address, "-accept", accepted, file), 3,
		"blocked-by-new ads.example. A # old: 192.0.2.1; new: 0.0.0.0",
		"different-local-answer nas.int. A 192.168.1.5 => 192.168.1.6",
	)

	for line, want := range map[string]string{
		"blocked nas.int A":                    `"blocked" is not a cause`,
		"blocked-by-new nas.int":               "a cause, a name and a type",
		"blocked-by-new nas..int A":            "nas..int",
		"blocked-by-new nas.int B":             `"B" is not a record type`,
		"blocked-by-new nas.int A 1.1.1.1 => ": "#",
	} {
		result := replay(t, old.address, new.address, "-accept", writeFile(t, "accepted", "\n"+line+"\n"), file)
		if result.Code != 1 || !strings.Contains(result.Stderr, want) || !strings.Contains(result.Stderr, "accepted:2:") {
			t.Errorf("%s: %+v, want %s", line, result, want)
		}
	}
}

func TestReplayOnlySendsOrdinaryQueriesAndSkipsOtherOnes(t *testing.T) {
	t.Parallel()
	old, new := startServer(t, nil), startServer(t, nil)
	file := writeFile(t, "queries.csv", "type,Note,domain,class\nA,,www.example,IN\nAXFR,,int,IN\nIXFR,,int,IN\nANY,,int,IN\nTXT,,version.bind,CH\n"+
		",,,\nNS,,,IN\nNONSENSE,,a.example,IN\nA,,a..example,IN\nA\n28,,www.example,1\nA,,WWW.example.,IN\n")
	second := writeFile(t, "more.csv", "Domain,Type\nwww.example,A\nmore.example,A\n")
	result := replay(t, old.address, new.address, file, second)
	requireReport(t, result, 0)
	for _, server := range []*fakeUpstream{old, new} {
		asked := map[string]int{}
		for _, q := range server.queries() {
			asked[questionOf(q)]++
			if q.OpCode != 0 || !q.RecursionDesired || q.Questions[0].Class != dnsmessage.ClassINET {
				t.Errorf("asked %+v", q)
			}
		}
		// The root's NS is asked too, but the fake does not record it, as it is also the check.
		if asked["1.0.168.192.in-addr.arpa. PTR"] != 1 || asked["localhost. AAAA"] != 1 || asked["name.home.arpa. A"] != 1 ||
			asked["int. AXFR"]+asked["int. IXFR"]+asked["int. ALL"]+asked["version.bind. TXT"]+asked["a.example. A"] != 0 || asked["www.example. A"] != 1 || asked["www.example. AAAA"] != 1 || asked["more.example. A"] != 1 {
			t.Errorf("asked %v", asked)
		}
	}
	requireText(t, result.Stdout, "# Captured queries: 6, with 4 different questions", "queries.csv:3", "queries.csv:6", "queries.csv:7", "queries.csv:9", "queries.csv:10", "queries.csv:11")
}

func TestReplayKeepsToItsRate(t *testing.T) {
	t.Parallel()
	// There are several of each kind of extra question, so that a kind that does not
	// wait for its turn saves more time than the process needs to start.
	const each = 5
	old, new := answers{}, answers{}
	var questions []string
	for i := range each {
		differs, alias, target, lossy := fmt.Sprintf("differs%d.example.", i), fmt.Sprintf("alias%d.int.", i), fmt.Sprintf("cdn%d.example.", i), fmt.Sprintf("lost%d.example.", i)
		questions = append(questions, differs+" A", alias+" A", lossy+" A")
		old[differs+" A"] = replying(address(differs, "192.168.1.1"))
		for last, server := range map[byte]answers{1: old, 2: new} {
			server[alias+" A"] = localAlias(alias, target, last)
			server[target+" A"] = replying(addressRecord(target, 60, last))
		}
		lost := false
		new[lossy+" A"] = func(q harness.UpstreamQuery) *dnsmessage.Message {
			if lost = !lost; lost {
				return nil
			}
			return q.Negative(dnsmessage.RCodeNameError)
		}
	}
	oldServer, newServer := startServer(t, old), startServer(t, new)
	const rate = 25
	start := time.Now()
	result := harness.Run(t, "", "replay", "-old", oldServer.address, "-new", newServer.address, "-rate", strconv.Itoa(rate), "-timeout", "1s", capture(t, questions...))
	took := time.Since(start)
	if result.Code != 3 || len(reported(result)) != each {
		t.Errorf("%+v", result)
	}
	requireText(t, result.Stdout, fmt.Sprintf("rotating public addresses: %d\n", each))
	const captured, special, askedAgain, retries, targets = 3 * each, 43, each, each, each
	// The fake records no question for the root's NS, which is the first check.
	if asked, want := len(oldServer.queries()), captured+special+askedAgain+targets; asked != want {
		t.Errorf("the old server was asked %d questions, want %d", asked, want)
	}
	if asked, want := len(newServer.queries()), captured+special+askedAgain+targets+retries; asked != want {
		t.Errorf("the new server was asked %d questions, want %d", asked, want)
	}
	const turns = 1 + captured + special + askedAgain + retries + 2*targets
	if least := turns * time.Second / rate; took < least {
		t.Errorf("%d turns at %d a second took %s, want at least %s", turns, rate, took, least)
	}
}

func TestReplayReportsQuestionsWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	silent := func(harness.UpstreamQuery) *dnsmessage.Message { return nil }
	lost := false
	old := startServer(t, answers{"both.example. A": silent, "limited.example. A": silent})
	new := startServer(t, answers{"one.example. A": silent, "both.example. A": silent, "lost.example. A": func(q harness.UpstreamQuery) *dnsmessage.Message {
		if lost = !lost; lost {
			return nil
		}
		return q.Negative(dnsmessage.RCodeNameError)
	}})
	result := replay(t, old.address, new.address, "-timeout", "1s", capture(t, "one.example A", "both.example A", "lost.example A", "limited.example A"))
	if got := reported(result); result.Code != 3 || len(got) != 3 || !strings.HasPrefix(got[0], "no-answer-from-old limited.example. A # old: no answer") ||
		!strings.HasPrefix(got[1], "no-answer-from-new one.example. A # old: NXDOMAIN; new: no answer") || !strings.HasPrefix(got[2], "no-answer-from-both both.example. A #") {
		t.Errorf("%+v", result)
	}
}

func TestReplayDoesNotStartWithMistakes(t *testing.T) {
	t.Parallel()
	server := startServer(t, nil)
	other := startServer(t, nil)
	file := capture(t, "www.example A")
	const nowhere = "127.0.0.1:1"
	for _, test := range []struct {
		code int
		want string
		args []string
	}{
		{2, "-old", []string{file}},
		{2, "-old", []string{"-old", "dns.example", "-new", other.address, file}},
		{2, "same server", []string{"-old", other.address, "-new", other.address, file}},
		{2, "-rate", []string{"-old", server.address, "-new", other.address, "-rate", "0", file}},
		{2, "-timeout", []string{"-old", server.address, "-new", other.address, "-timeout", "0s", file}},
		{2, "at least one file", []string{"-old", server.address, "-new", other.address}},
		{1, "the old server " + nowhere, []string{"-old", nowhere, "-new", other.address, file}},
		{1, "the new server " + nowhere, []string{"-old", server.address, "-new", nowhere, file}},
		{1, "Domain", []string{"-old", server.address, "-new", other.address, writeFile(t, "queries.csv", "www.example,A\n")}},
		{1, "no question", []string{"-old", server.address, "-new", other.address, capture(t)}},
		{1, "missing.csv", []string{"-old", server.address, "-new", other.address, "missing.csv"}},
	} {
		result := harness.Run(t, "", append([]string{"replay"}, test.args...)...)
		if result.Code != test.code || result.Stdout != "" || !strings.Contains(result.Stderr, test.want) {
			t.Errorf("%q: %+v, want exit code %d and %q", test.args, result, test.code, test.want)
		}
	}
	if asked := server.queries(); len(asked) != 0 {
		t.Errorf("asked %+v", asked)
	}
}

func TestReplayRecognisesWhatCadastreBlocks(t *testing.T) {
	t.Parallel()
	everywhere := func(q harness.UpstreamQuery) *dnsmessage.Message {
		if q.Questions[0].Type != dnsmessage.TypeA {
			return q.Negative(dnsmessage.RCodeSuccess, soaRecord("example.", 60, 60))
		}
		return q.Reply(addressRecord(q.Name(), 60, 1))
	}
	// The node answers special names itself, and this upstream does not. None of them
	// may look blocked.
	accepted := writeFile(t, "accepted", "missing-name-on-new * *\nmissing-records-on-new * *\nmissing-records-on-old localhost *\nmissing-records-on-old *.localhost *\ndifferent-local-answer localhost A\ndifferent-local-answer *.localhost A\n")
	for blockedAnswer, want := range map[client.FilteringPolicySettingsBlockedAnswer]string{"zero-address": "0.0.0.0", "nxdomain": "NXDOMAIN"} {
		node, upstream := startForwarding(t, everywhere)
		policy := createPolicy(t, node, client.FilteringPolicySettings{Name: "strict", Block: &[]string{"ads.example"}, BlockedAnswer: &blockedAnswer})
		setDefaultPolicy(t, node, policy.Id)
		result := replay(t, upstream.address, node.DNSAddresses[0], "-accept", accepted, capture(t, "ads.example A", "www.example A", "www.example AAAA"))
		requireReport(t, result, 3, "blocked-by-new ads.example. A # old: 192.0.2.1; new: "+want)
	}
}

func TestReplayTellsRotatingAddressesBehindALocalAliasFromLocalOnes(t *testing.T) {
	t.Parallel()
	old := startServer(t, answers{
		"blog.int. A":         localAlias("blog.int.", "cdn.example.", 1),
		"cdn.example. A":      replying(addressRecord("cdn.example.", 60, 1)),
		"far.int. A":          authoritative(replying(cname("far.int.", 60, "www.cdn.example."), cname("www.cdn.example.", 60, "lb.cdn.example."), cname("lb.cdn.example.", 60, "edge.cdn.example."), addressRecord("edge.cdn.example.", 60, 1))),
		"www.cdn.example. A":  replying(addressRecord("www.cdn.example.", 60, 1)),
		"lb.cdn.example. A":   code(dnsmessage.RCodeServerFailure),
		"edge.cdn.example. A": replying(addressRecord("edge.cdn.example.", 60, 1)),
		"shop.int. A":         localAlias("shop.int.", "web.int.", 1),
		"web.int. A":          authoritative(replying(addressRecord("web.int.", 60, 1))),
		"moved.int. A":        localAlias("moved.int.", "a.example.", 1),
		"deep.int. A":         authoritative(replying(cname("deep.int.", 60, "web.int."), cname("web.int.", 60, "a.int."), addressRecord("a.int.", 60, 1))),
		"a.int. A":            authoritative(replying(addressRecord("a.int.", 60, 1))),
	})
	new := startServer(t, answers{
		"blog.int. A":         localAlias("blog.int.", "cdn.example.", 2),
		"cdn.example. A":      replying(addressRecord("cdn.example.", 60, 2)),
		"far.int. A":          authoritative(replying(cname("far.int.", 60, "www.cdn.example."), cname("www.cdn.example.", 60, "lb.cdn.example."), cname("lb.cdn.example.", 60, "edge.cdn.example."), addressRecord("edge.cdn.example.", 60, 2))),
		"www.cdn.example. A":  replying(addressRecord("www.cdn.example.", 60, 1)),
		"lb.cdn.example. A":   code(dnsmessage.RCodeServerFailure),
		"edge.cdn.example. A": replying(addressRecord("edge.cdn.example.", 60, 2)),
		"shop.int. A":         localAlias("shop.int.", "web.int.", 2),
		"web.int. A":          authoritative(replying(addressRecord("web.int.", 60, 2))),
		"moved.int. A":        localAlias("moved.int.", "b.example.", 2),
		"deep.int. A":         authoritative(replying(cname("deep.int.", 60, "web.int."), cname("web.int.", 60, "b.int."), addressRecord("b.int.", 60, 2))),
		"b.int. A":            authoritative(replying(addressRecord("b.int.", 60, 2))),
	})
	result := replay(t, old.address, new.address, capture(t, "blog.int A", "shop.int A", "moved.int A", "deep.int A", "far.int A"))
	requireReport(t, result, 3,
		"different-local-answer deep.int. A 192.0.2.1 => 192.0.2.2",
		"different-local-answer moved.int. A (public-address) behind a.example. => (public-address) behind b.example. # old: 192.0.2.1; new: 192.0.2.2",
		"different-local-answer shop.int. A 192.0.2.1 => 192.0.2.2",
	)
	requireText(t, result.Stdout, "rotating public addresses: 2\n")
}

func TestReplayReportsALocalAliasWhoseTargetGetsNoAnswer(t *testing.T) {
	t.Parallel()
	lost := false
	old := startServer(t, answers{
		"shop.int. A":   localAlias("shop.int.", "web.int.", 1),
		"web.int. A":    func(harness.UpstreamQuery) *dnsmessage.Message { return nil },
		"wiki.int. A":   localAlias("wiki.int.", "broken.int.", 1),
		"broken.int. A": code(dnsmessage.RCodeServerFailure),
		"once.int. A":   localAlias("once.int.", "lossy.int.", 1),
		"lossy.int. A": func(q harness.UpstreamQuery) *dnsmessage.Message {
			if lost = !lost; lost {
				return nil
			}
			return authoritative(replying(addressRecord("lossy.int.", 60, 1)))(q)
		},
	})
	new := startServer(t, answers{
		"shop.int. A":   localAlias("shop.int.", "web.int.", 2),
		"web.int. A":    authoritative(replying(addressRecord("web.int.", 60, 2))),
		"wiki.int. A":   localAlias("wiki.int.", "broken.int.", 2),
		"broken.int. A": authoritative(replying(addressRecord("broken.int.", 60, 2))),
		"once.int. A":   localAlias("once.int.", "lossy.int.", 2),
		"lossy.int. A":  authoritative(replying(addressRecord("lossy.int.", 60, 2))),
	})
	result := replay(t, old.address, new.address, "-timeout", "500ms", capture(t, "shop.int A", "wiki.int A", "once.int A"))
	got := reported(result)
	if result.Code != 3 || len(got) != 3 || !strings.HasPrefix(got[0], "no-answer-from-old shop.int. A # old: web.int.: no answer") ||
		got[1] != "error-from-old wiki.int. A # old: broken.int.: SERVFAIL; new: 192.0.2.2" ||
		got[2] != "different-local-answer once.int. A 192.0.2.1 => 192.0.2.2" {
		t.Errorf("%+v", result)
	}
}

func TestAcceptedDifferenceStaysAcceptedWhenAPublicAddressRotates(t *testing.T) {
	t.Parallel()
	service := func(name, port, hint, key string) dnsmessage.Resource {
		return rawRecord(name, dnsmessage.TypeHTTPS, 60, "\x00\x01\x00\x00\x03\x00\x02"+port+"\x00\x04\x00\x04"+hint+"\x00\x05\x00\x03"+key)
	}
	const local = "\xc0\xa8\x01\x05"
	run := func(day byte, target, localAddress string, args ...string) harness.Result {
		public := "\xc0\x00\x02" + string(rune(day))
		key := "ab" + string(rune(day))
		old := startServer(t, answers{
			"www.example. A":      replying(address("www.example.", localAddress)),
			"web.example. HTTPS":  replying(service("web.example.", "\x01\xbb", local, key)),
			"port.example. HTTPS": replying(service("port.example.", "\x01\xbb", public, key)),
			"blog.int. A":         localAlias("blog.int.", "a.example.", day),
		})
		publicAddresses := []dnsmessage.Resource{addressRecord("www.example.", 60, day)}
		if day > 1 {
			publicAddresses = append(publicAddresses, addressRecord("www.example.", 60, day+10))
		}
		new := startServer(t, answers{
			"www.example. A":      replying(publicAddresses...),
			"web.example. HTTPS":  replying(service("web.example.", "\x01\xbb", public, key)),
			"port.example. HTTPS": replying(service("port.example.", "\x01\xbc", public, key)),
			"blog.int. A":         localAlias("blog.int.", target, day+20),
		})
		return replay(t, old.address, new.address, append(args, capture(t, "www.example A", "web.example HTTPS", "port.example HTTPS", "blog.int A"))...)
	}
	first := run(1, "b.example.", "192.168.1.5")
	if first.Code != 3 || len(reported(first)) != 4 {
		t.Fatalf("%+v", first)
	}
	accepted := writeFile(t, "accepted", first.Stdout)
	requireReport(t, run(2, "b.example.", "192.168.1.5", "-accept", accepted), 0)
	requireReport(t, run(3, "c.example.", "192.168.1.6", "-accept", accepted), 3,
		"different-local-answer blog.int. A (public-address) behind a.example. => (public-address) behind c.example. # old: 192.0.2.3; new: 192.0.2.23",
		"different-local-answer www.example. A 192.168.1.6 => (public-address) # old: 192.168.1.6; new: 192.0.2.13, 192.0.2.3")
}

func TestAcceptedLinesCoverNoMoreThanTheySay(t *testing.T) {
	t.Parallel()
	old := startServer(t, answers{
		"*.example. A":      replying(addressRecord("*.example.", 60, 1)),
		"other.example. A":  replying(addressRecord("other.example.", 60, 1)),
		"*. A":              replying(addressRecord("*.", 60, 1)),
		"txt.example. TXT":  replying(resource("txt.example.", 60, &dnsmessage.TXTResource{TXT: []string{`a " # b`}})),
		"hash.example. PTR": replying(resource("hash.example.", 60, &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("#x.example.")})),
	})
	new := startServer(t, answers{
		"txt.example. TXT":  replying(resource("txt.example.", 60, &dnsmessage.TXTResource{TXT: []string{"c"}})),
		"hash.example. PTR": replying(resource("hash.example.", 60, &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("#y.example.")})),
	})
	captured := capture(t, "*.example A", "* A", "txt.example TXT", "hash.example PTR")
	first := replay(t, old.address, new.address, captured)
	requireReport(t, first, 3,
		`missing-name-on-new \042. A # old: 192.0.2.1; new: NXDOMAIN`,
		`missing-name-on-new \042.example. A # old: 192.0.2.1; new: NXDOMAIN`,
		`different-answer hash.example. PTR \035x.example. => \035y.example.`,
		`different-answer txt.example. TXT "a \" # b" => "c"`,
	)
	accepted := writeFile(t, "accepted", strings.ReplaceAll(first.Stdout, `=> "c"`, `=> "c"  # a comment`))
	requireReport(t, replay(t, old.address, new.address, "-accept", accepted, captured, capture(t, "other.example A")), 3,
		"missing-name-on-new other.example. A # old: 192.0.2.1; new: NXDOMAIN")
}

func TestAcceptedDifferenceComesBackWhenAZoneOfTheServerChanges(t *testing.T) {
	t.Parallel()
	const typeHTTPS = dnsmessage.TypeHTTPS
	hint := func(name string, port, last byte) dnsmessage.Resource {
		return rawRecord(name, typeHTTPS, 60, "\x00\x01\x00\x00\x03\x00\x02\x01"+string([]byte{port})+"\x00\x04\x00\x04\xc0\x00\x02"+string([]byte{last}))
	}
	old := startServer(t, answers{
		"shop.int. A":     replying(address("shop.int.", "192.168.1.5")),
		"moved.int. A":    localAlias("moved.int.", "a.int.", 1),
		"a.int. A":        authoritative(replying(addressRecord("a.int.", 60, 1))),
		"port.int. HTTPS": replying(hint("port.int.", 1, 1)),
		"far.int. A":      replying(address("far.int.", "192.168.1.5")),
		"both.int. A":     authoritative(replying(cname("both.int.", 60, "mid.int."), cname("mid.int.", 60, "a.example."), addressRecord("a.example.", 60, 1))),
		"mid.int. A":      localAlias("mid.int.", "a.example.", 1),
		"a.example. A":    replying(addressRecord("a.example.", 60, 1)),
	})
	// far is the target that the new server's own zone gives for web.far.int, and last
	// the end of every address in its zone.
	run := func(far string, last byte, args ...string) harness.Result {
		farAnswer := []dnsmessage.Resource{cname("web.far.int.", 60, far), addressRecord(far, 60, last)}
		new := startServer(t, answers{
			"shop.int. A":     localAlias("shop.int.", "web.int.", last),
			"moved.int. A":    localAlias("moved.int.", "web.int.", last),
			"web.int. A":      authoritative(replying(addressRecord("web.int.", 60, last))),
			"port.int. HTTPS": authoritative(replying(cname("port.int.", 60, "web.int."), hint("web.int.", 2, last))),
			"web.int. HTTPS":  authoritative(replying(hint("web.int.", 2, last))),
			"far.int. A":      authoritative(replying(append([]dnsmessage.Resource{cname("far.int.", 60, "web.far.int.")}, farAnswer...)...)),
			"web.far.int. A":  authoritative(replying(farAnswer...)),
			far + " A":        replying(addressRecord(far, 60, last)),
			"both.int. A":     authoritative(replying(cname("both.int.", 60, "mid.int."), cname("mid.int.", 60, "b.example."), addressRecord("b.example.", 60, last))),
			"mid.int. A":      localAlias("mid.int.", "b.example.", last),
			"b.example. A":    replying(addressRecord("b.example.", 60, last)),
		})
		return replay(t, old.address, new.address, append(args, capture(t, "shop.int A", "moved.int A", "port.int HTTPS", "far.int A", "both.int A"))...)
	}
	first := run("cdn.example.", 2)
	requireReport(t, first, 3,
		"different-local-answer both.int. A (public-address) behind mid.int., a.example. => (public-address) behind mid.int., b.example. # old: 192.0.2.1; new: 192.0.2.2",
		"different-local-answer far.int. A 192.168.1.5 => (public-address) behind web.far.int., cdn.example. # old: 192.168.1.5; new: 192.0.2.2",
		"different-local-answer moved.int. A 192.0.2.1 => 192.0.2.2",
		`different-local-answer port.int. HTTPS 1 . port="257" => 1 . port="258" ipv4hint="192.0.2.2" # old: 1 . port="257" ipv4hint="192.0.2.1"; new: 1 . port="258" ipv4hint="192.0.2.2"`,
		"different-local-answer shop.int. A 192.168.1.5 => 192.0.2.2",
	)
	accepted := writeFile(t, "accepted", first.Stdout)
	requireReport(t, run("cdn.example.", 2, "-accept", accepted), 0)
	requireReport(t, run("other.example.", 3, "-accept", accepted), 3,
		"different-local-answer far.int. A 192.168.1.5 => (public-address) behind web.far.int., other.example. # old: 192.168.1.5; new: 192.0.2.3",
		"different-local-answer moved.int. A 192.0.2.1 => 192.0.2.3",
		`different-local-answer port.int. HTTPS 1 . port="257" => 1 . port="258" ipv4hint="192.0.2.3" # old: 1 . port="257" ipv4hint="192.0.2.1"; new: 1 . port="258" ipv4hint="192.0.2.3"`,
		"different-local-answer shop.int. A 192.168.1.5 => 192.0.2.3",
	)
}
