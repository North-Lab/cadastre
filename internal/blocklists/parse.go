package blocklists

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/wire"
)

// ruleForEverySite is the start of an adblock rule such as "##.banner", which is
// not supported, but is no comment either: a selector follows the signs directly.
var ruleForEverySite = regexp.MustCompile(`^#[@?$]{0,2}#([.#][A-Za-z_-]*[A-Za-z]|[A-Za-z]|\[[A-Za-z]|:[a-z]|\+js\(|\^[a-z])`)

// parse reads a list of plain domains, a hosts file or simple adblock rules, or a
// mix of them. It counts the lines that it does not support.
func parse(from io.Reader, most limits) (domains filtering.Domains, skipped int, err error) {
	domains = filtering.Domains{}
	lines := bufio.NewScanner(from)
	lines.Buffer(nil, most.line)
	started := false
	for lines.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(lines.Text(), "\ufeff"))
		if line == "" {
			continue
		}
		if !started && line[0] == '<' {
			return nil, 0, errors.New("it is a web page")
		}
		started = true
		if strings.ContainsRune("#![", rune(line[0])) {
			if ruleForEverySite.MatchString(line) {
				skipped++
			}
			continue
		}
		names := namesIn(line)
		if len(names) == 0 {
			skipped++
		}
		for _, name := range names {
			domains[name] = true
			if len(domains) > most.domains {
				return nil, 0, fmt.Errorf("it has more than %d domains", most.domains)
			}
		}
	}
	if err := lines.Err(); err != nil {
		return nil, 0, fmt.Errorf("it cannot be read: %w", err)
	}
	if len(domains) == 0 {
		return nil, 0, fmt.Errorf("it has no domains, and %d lines that are not supported", skipped)
	}
	return domains, skipped, nil
}

// namesIn returns nothing for a line that is not understood completely, because
// a part of a rule can mean more than the rule does.
func namesIn(line string) []wire.Name {
	if rule, ok := strings.CutPrefix(line, "||"); ok {
		domain, ok := strings.CutSuffix(rule, "^")
		if !ok {
			return nil
		}
		return parseDomains(domain)
	}
	fields := strings.Fields(line)
	for i, field := range fields {
		if field[0] == '#' {
			fields = fields[:i]
			break
		}
	}
	if len(fields) == 1 {
		return parseDomains(fields[0])
	}
	// Any other address in a hosts file redirects the name instead of blocking it.
	if address, err := netip.ParseAddr(fields[0]); err != nil || !address.IsUnspecified() && !address.IsLoopback() {
		return nil
	}
	return parseDomains(fields[1:]...)
}

func parseDomains(texts ...string) []wire.Name {
	names := make([]wire.Name, len(texts))
	for i, text := range texts {
		if strings.ContainsFunc(text, isForeign) {
			return nil
		}
		name, err := wire.ParseName(text)
		if err != nil || !isBelowTopLevel(name) {
			return nil
		}
		names[i] = name.Key()
	}
	return names
}

func isForeign(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
}

// isBelowTopLevel is false for names such as "local" in a hosts file, which would
// block everything below them, and for IP addresses.
func isBelowTopLevel(name wire.Name) bool {
	labels := strings.Split(strings.TrimSuffix(string(name), "."), ".")
	return len(labels) > 1 && strings.Trim(labels[len(labels)-1], "0123456789") != ""
}
