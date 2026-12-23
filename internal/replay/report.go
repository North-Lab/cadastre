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
	known := 0
	for _, c := range causes {
		var lines []string
		for _, d := range r.byCause[c.cause] {
			if accepted.covers(d) {
				known++
				continue
			}
			lines = append(lines, d.line())
		}
		if count += len(lines); len(lines) > 0 {
			fmt.Fprintf(&groups, "\n# %s: %d\n%s\n", c.title, len(lines), strings.Join(lines, "\n"))
		}
	}

	fmt.Fprintf(&b, "# Captured queries: %d, with %d different questions\n# Special names asked too: %d\n", captured.Queries, len(captured.Questions), len(captured.special()))
	fmt.Fprintf(&b, "# Same answer: %d\n", r.same)
	for _, c := range expectedCauses {
		found := r.byCause[c.cause]
		if len(found) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# Expected, %s: %d\n", c.title, len(found))
		if showExpected {
			for _, d := range found {
				fmt.Fprintf(&b, "#   %s # old: %s; new: %s\n", d.question, d.old.withAliases(), d.new.withAliases())
			}
		}
	}
	fmt.Fprintf(&b, "# Accepted: %d\n", known)
	fmt.Fprintf(&b, "# Not accepted: %d\n", count)
	for _, s := range captured.Skipped {
		fmt.Fprintf(&b, "# Skipped, %s: %d, first at %s\n", s.Reason, s.Queries, s.First)
	}
	return b.String() + groups.String(), count
}

func (d difference) line() string {
	if d.cause.isAboutValues() {
		return fmt.Sprintf("%s %s %s", d.cause, d.question, d.values())
	}
	return fmt.Sprintf("%s %s # old: %s; new: %s", d.cause, d.question, d.old, d.new)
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
