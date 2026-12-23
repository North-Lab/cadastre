package replay

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/wire"
)

// Accepted has the accepted differences that a report leaves out.
type Accepted []acceptance

type acceptance struct {
	cause Cause
	// name is empty for every name, and below is for all names under it.
	name    wire.Name
	below   bool
	anyType bool
	ofType  wire.Type
	// values is empty for every value.
	values string
}

// ReadAccepted reads lines as a report writes them: a cause, a name, a type and
// perhaps the values. A * is every name or type, and *.example.com every name
// below example.com.
func ReadAccepted(file string, r io.Reader) (Accepted, error) {
	var accepted Accepted
	lines := bufio.NewScanner(r)
	const longestLine = 1 << 20
	lines.Buffer(nil, longestLine)
	for number := 1; lines.Scan(); number++ {
		line := strings.TrimSpace(lines.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		a, err := parseAcceptance(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", file, number, err)
		}
		accepted = append(accepted, a)
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return accepted, nil
}

func parseAcceptance(line string) (acceptance, error) {
	var fields [3]string
	rest := line
	for i := range fields {
		end := strings.IndexAny(rest, " \t")
		if end < 0 {
			end = len(rest)
		}
		fields[i], rest = rest[:end], strings.TrimSpace(rest[end:])
	}
	if fields[2] == "" || fields[2][0] == '#' {
		return acceptance{}, fmt.Errorf("%q is not a cause, a name and a type", line)
	}
	a := acceptance{cause: Cause(fields[0])}
	if !slices.ContainsFunc(causes, func(c causeText) bool { return c.cause == a.cause }) {
		return acceptance{}, fmt.Errorf("%q is not a cause of a difference", fields[0])
	}
	if fields[1] != "*" {
		text, below := strings.CutPrefix(fields[1], "*.")
		name, err := wire.ParseName(text)
		if err != nil {
			return acceptance{}, err
		}
		a.name, a.below = name.Key(), below
	}
	if a.anyType = fields[2] == "*"; !a.anyType {
		recordType, err := parseType(fields[2])
		if err != nil {
			return acceptance{}, err
		}
		a.ofType = recordType
	}
	if rest = withoutComment(rest); rest != "" {
		if !a.cause.isAboutValues() {
			return acceptance{}, fmt.Errorf("%s has no values to accept; put # in front of a comment", a.cause)
		}
		a.values = rest
	}
	return a, nil
}

func (a Accepted) covers(d difference) bool {
	return slices.ContainsFunc(a, func(a acceptance) bool {
		return a.cause == d.cause && a.coversName(d.question.Name) && (a.anyType || a.ofType == d.question.Type) &&
			(a.values == "" || a.values == d.values())
	})
}

func (a acceptance) coversName(name wire.Name) bool {
	if a.name == "" {
		return true
	}
	if !a.below {
		return name == a.name
	}
	labels, ok := name.LabelsBelow(a.name)
	return ok && len(labels) > 0
}

func withoutComment(text string) string {
	if start := commentStart(text); start >= 0 {
		return strings.TrimSpace(text[:start])
	}
	return text
}

// escapeComment keeps a name in a value that starts with # from being read as a
// comment.
func escapeComment(text string) string {
	for start := commentStart(text); start >= 0; start = commentStart(text) {
		text = text[:start] + `\035` + text[start+1:]
	}
	return text
}

// commentStart finds a # that starts a word outside quotes.
func commentStart(text string) int {
	quoted := false
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '"':
			quoted = !quoted
		case '#':
			if !quoted && (i == 0 || text[i-1] == ' ' || text[i-1] == '\t') {
				return i
			}
		}
	}
	return -1
}
