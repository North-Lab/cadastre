// Package replay asks two DNS servers the same captured queries and groups
// the answers that differ by cause.
package replay

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/North-Lab/cadastre/internal/wire"
)

type Question struct {
	Name wire.Name
	Type wire.Type
}

// String escapes the star of a wildcard that was asked for by its own name, because
// in accepted differences a star stands for other names.
func (q Question) String() string {
	name := q.Name.ZoneFileText()
	if rest, ok := strings.CutPrefix(name, "*."); ok {
		name = `\042.` + rest
	}
	return name + " " + q.Type.String()
}

// Captured is what the files with captured queries hold.
type Captured struct {
	// Questions has each question once, however often it was captured.
	Questions []Question
	// Queries counts the captured queries behind Questions.
	Queries int
	// Skipped has the reasons for leaving queries out.
	Skipped []Skipped

	seen map[Question]bool
}

type Skipped struct {
	Reason  string
	Queries int
	// First is where the first of them is.
	First string
}

// Read adds the queries of a CSV file, whose first line names its columns. Only
// Domain, Type and Class are used, and Class can be missing.
func (c *Captured) Read(file string, r io.Reader) error {
	buffered := bufio.NewReader(r)
	const byteOrderMark = "\ufeff"
	if start, _ := buffered.Peek(len(byteOrderMark)); string(start) == byteOrderMark {
		buffered.Discard(len(byteOrderMark))
	}
	lines := csv.NewReader(buffered)
	lines.ReuseRecord = true
	header, err := lines.Read()
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %w", file, err)
	}
	column := func(name string) int {
		return slices.IndexFunc(header, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), name) })
	}
	domain, recordType, class := column("Domain"), column("Type"), column("Class")
	if domain < 0 || recordType < 0 {
		return fmt.Errorf("%s: the first line does not name the columns Domain and Type", file)
	}
	for {
		fields, err := lines.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil && !errors.Is(err, csv.ErrFieldCount) {
			return fmt.Errorf("%s: %w", file, err)
		}
		line, _ := lines.FieldPos(0)
		where := fmt.Sprintf("%s:%d", file, line)
		if err != nil {
			c.skip("a line with another number of columns than the first", where)
			continue
		}
		if class >= 0 && fields[class] != "" && fields[class] != "1" && !strings.EqualFold(fields[class], "IN") {
			c.skip("a class other than IN", where)
			continue
		}
		q, reason := parseQuestion(fields[domain], fields[recordType])
		if reason != "" {
			c.skip(reason, where)
			continue
		}
		c.add(q)
	}
}

func parseQuestion(domain, typeText string) (q Question, reason string) {
	if typeText == "" {
		return q, "no question"
	}
	if domain == "" {
		// Technitium writes the root like this.
		domain = "."
	}
	name, err := wire.ParseName(domain)
	if err != nil {
		return q, "a name that Cadastre does not support"
	}
	recordType, err := parseType(typeText)
	if err != nil {
		return q, "an unknown record type"
	}
	if !recordType.IsForOneAnswer() || recordType == wire.TypeANY {
		return q, "a zone transfer, ANY or another type that is no ordinary question"
	}
	return Question{name.Key(), recordType}, ""
}

// parseType also reads a bare number, which Technitium writes for a type that
// it has no name for.
func parseType(text string) (wire.Type, error) {
	if number, err := strconv.ParseUint(text, 10, 16); err == nil {
		return wire.Type(number), nil
	}
	return wire.ParseAnyType(strings.ToUpper(text))
}

func (c *Captured) add(q Question) {
	c.Queries++
	if c.seen[q] {
		return
	}
	if c.seen == nil {
		c.seen = map[Question]bool{}
	}
	c.seen[q] = true
	c.Questions = append(c.Questions, q)
}

func (c *Captured) has(q Question) bool { return c.seen[q] }

func (c *Captured) skip(reason, where string) {
	i := slices.IndexFunc(c.Skipped, func(s Skipped) bool { return s.Reason == reason })
	if i < 0 {
		i = len(c.Skipped)
		c.Skipped = append(c.Skipped, Skipped{Reason: reason, First: where})
	}
	c.Skipped[i].Queries++
}
