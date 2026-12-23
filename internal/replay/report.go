package replay

import (
	"fmt"
	"slices"
	"strings"
)

type Report struct {
	same    int
	byCause map[Cause][]difference
}

func newReport(differences []difference) *Report {
	r := &Report{byCause: map[Cause][]difference{}}
	for _, d := range differences {
		if d.cause == same {
			r.same++
			continue
		}
		r.byCause[d.cause] = append(r.byCause[d.cause], d)
	}
	for _, found := range r.byCause {
		slices.SortFunc(found, func(a, b difference) int { return strings.Compare(a.question.String(), b.question.String()) })
	}
	return r
}

// Format writes the report, and returns how many differences it has that are
// not accepted. Each is one line that ReadAccepted accepts, and the rest are
// comments, so that a whole report is also a file of accepted differences.
func (r *Report) Format(captured *Captured, accepted Accepted, showExpected bool) (text string, count int) {
	var b, groups strings.Builder
	known, notCaptured := 0, 0
	for _, c := range causes {
		var lines []string
		for _, d := range r.byCause[c.cause] {
			if accepted.covers(d) {
				known++
				continue
			}
			if !captured.has(d.question) {
				notCaptured++
			}
			lines = append(lines, d.line(captured.has(d.question)))
		}
		if count += len(lines); len(lines) > 0 {
			fmt.Fprintf(&groups, "\n# %s: %d\n%s\n", c.title, len(lines), strings.Join(lines, "\n"))
		}
	}

	fmt.Fprintf(&b, "# Captured queries: %d, with %d different questions\n# Questions about special names asked too, not captured: %d\n", captured.Queries, len(captured.Questions), len(captured.special()))
	fmt.Fprintf(&b, "# Same answer: %d\n", r.same)
	for _, c := range expectedCauses {
		found := r.byCause[c.cause]
		if len(found) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# Expected, %s: %d\n", c.title, len(found))
		if showExpected {
			for _, d := range found {
				fmt.Fprintf(&b, "#   %s # %sold: %s; new: %s\n", d.question, mark(captured.has(d.question)), d.old.withAliases(), d.new.withAliases())
			}
		}
	}
	fmt.Fprintf(&b, "# Accepted: %d\n", known)
	fmt.Fprintf(&b, "# Not accepted: %d, of which not captured: %d\n", count, notCaptured)
	for _, s := range captured.Skipped {
		fmt.Fprintf(&b, "# Skipped, %s: %d, first at %s\n", s.Reason, s.Queries, s.First)
	}
	return b.String() + groups.String(), count
}

func (d difference) line(captured bool) string {
	line := fmt.Sprintf("%s %s", d.cause, d.question)
	if d.cause.isAboutValues() {
		line += " " + d.values()
		if captured && d.old.lasting() == d.old.String() && d.new.lasting() == d.new.String() {
			return line
		}
	}
	return fmt.Sprintf("%s # %sold: %s; new: %s", line, mark(captured), d.old, d.new)
}

// mark keeps a question that no client is known to have asked from being taken
// for a captured one.
func mark(captured bool) string {
	if captured {
		return ""
	}
	return "not captured; "
}

func (a answer) withAliases() string {
	if len(a.aliases) == 0 {
		return a.String()
	}
	names := make([]string, len(a.aliases))
	for i, alias := range a.aliases {
		names[i] = alias.ZoneFileText()
	}
	return a.String() + " through " + strings.Join(names, ", ")
}
