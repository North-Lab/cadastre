package wire

import (
	"strings"
	"testing"
)

func TestParseName(t *testing.T) {
	t.Parallel()
	label := strings.Repeat("a", 63)
	longest := strings.Repeat(label+".", 3) + strings.Repeat("a", 61)
	for text, want := range map[string]Name{
		"home.example":                "home.example.",
		"WWW.Home.example.":           "WWW.Home.example.",
		".":                           ".",
		"HP Printer.home.example":     "HP Printer.home.example.",
		`HP\ Printer.home.example`:    "HP Printer.home.example.",
		`HP\032Printer.home.example.`: "HP Printer.home.example.",
		`a\\b.example.`:               `a\b.example.`,
		"*.home.example.":             "*.home.example.",
		longest:                       Name(longest + "."),
	} {
		if got, err := ParseName(text); err != nil || got != want {
			t.Errorf("ParseName(%q) = %q, %v, want %q", text, got, err, want)
		}
	}
	for text, reason := range map[string]string{
		"":                  "empty",
		"..":                "empty label",
		"a..example":        "empty label",
		".example":          "empty label",
		label + "a.example": "longer than 63",
		longest + "a":       "longer than 255",
		`HP 4\.1.example`:   "dot inside a label",
		`HP 4\0461.example`: "dot inside a label",
		`a\03`:              "incomplete",
		`a\256.example`:     "above 255",
		`a\`:                "ends in a backslash",
		"a\nb.example":      "control character",
		"bücher.example":    "xn--",
	} {
		if got, err := ParseName(text); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("ParseName(%q) = %q, %v, want an error about %q", text, got, err, reason)
		}
	}
}

func TestKeyFoldsOnlyASCIILetters(t *testing.T) {
	t.Parallel()
	if got := Name("wWw.\xc3\x89[@Z.").Key(); got != "www.\xc3\x89[@z." {
		t.Errorf("key %q", got)
	}
}

func TestLabelsBelow(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, zone Name
		want       string
		below      bool
	}{
		{"a.b.example.", "example.", "a b", true},
		{"example.", "example.", "", true},
		{"badexample.", "example.", "", false},
		{"example.", "a.example.", "", false},
		{"a.example.", ".", "a example", true},
		{".", ".", "", true},
	} {
		labels, below := test.name.LabelsBelow(test.zone)
		if got := strings.Join(labels, " "); got != test.want || below != test.below {
			t.Errorf("%q below %q: %q, %v", test.name, test.zone, got, below)
		}
	}
}

func TestMove(t *testing.T) {
	t.Parallel()
	label := strings.Repeat("a", 63)
	longest := Name(strings.Repeat(label+".", 3) + strings.Repeat("a", 61) + ".")
	for _, test := range []struct {
		name, from, to, want Name
		fits                 bool
	}{
		{"A.b.Example.", "example.", "test.", "A.b.test.", true},
		{"a.example.", "example.", ".", "a.", true},
		{"a.example.", ".", "test.", "a.example.test.", true},
		{longest, longest[62:], longest[62:], longest, true},
		{longest, longest[62:], "a." + longest[62:], "", false},
	} {
		if got, fits := test.name.Move(test.from, test.to); fits != test.fits || got != test.want {
			t.Errorf("%q from %q to %q: %q, %v", test.name, test.from, test.to, got, fits)
		}
	}
}
