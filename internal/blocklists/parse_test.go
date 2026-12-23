package blocklists

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

var listsOfEveryForm = map[string]struct {
	list    string
	want    []string
	skipped int
}{
	"plain domains": {"\ufeff# ads\r\nads.example\r\n\r\nTracker.Example.  # why\r\nx_y.xn--bcher-kva.example\r\nads.example\r\n",
		[]string{"ads.example.", "tracker.example.", "x_y.xn--bcher-kva.example."}, 0},
	"hosts file": {"127.0.0.1 localhost\n::1\tlocalhost ip6-loopback\nfe80::1%lo0 localhost\n0.0.0.0 0.0.0.0\n0.0.0.0 local\n" +
		"0.0.0.0 ads.example\n127.0.0.1\ta.example  b.example # two\n:: v6.example\n::1 one.example\n",
		[]string{"a.example.", "ads.example.", "b.example.", "one.example.", "v6.example."}, 5},
	"redirections in a hosts file": {"192.0.2.1 nas.example\n0.0.0.0 ads.example\n", []string{"ads.example."}, 1},
	"adblock rules": {"[Adblock Plus 2.0]\n! Title: ads\n||ads.example^\n||Sub.Tracker.example^\n||part.example^$third-party\n||*.wild.example^\n" +
		"||path.example/ads^\n||open.example\n@@||good.example^\nexample.com##.banner\n/ads[0-9]+/\n|https://x.example|\n",
		[]string{"ads.example.", "sub.tracker.example."}, 8},
	"adblock rules for every site": {"##.banner\n###ad-top\n##div[id^=\"ad\"]\n##[href*=\"ads.\"]\n##:not(a)\n##+js(noeval)\n##^script\n#@#.ad\n#?#.ad:has(a)\n||ads.example^\n",
		[]string{"ads.example."}, 9},
	"comments with number signs": {"#\n# text\n#text\n##\n## text\n### text\n####\n#### text ####\n##-----\n##*****\n##.....\n#@# text\nads.example\n",
		[]string{"ads.example."}, 0},
	"names that are no domains": {"com\n*.wild.example\na..b\n-\n192.0.2.1\nbücher.example\n" + strings.Repeat("a", 64) + ".example\na\\.b.example\nok.example\n",
		[]string{"ok.example."}, 8},
}

func TestListsOfEveryFormAreRead(t *testing.T) {
	t.Parallel()
	for name, test := range listsOfEveryForm {
		domains, skipped, err := parse(strings.NewReader(test.list), maximum)
		got := []string{}
		for domain := range maps.Keys(domains) {
			got = append(got, string(domain))
		}
		slices.Sort(got)
		if err != nil || skipped != test.skipped || !slices.Equal(got, test.want) {
			t.Errorf("%s: %q, %d skipped, %v; want %q, %d skipped", name, got, skipped, err, test.want, test.skipped)
		}
	}
}

func TestWhatIsNoListIsRefused(t *testing.T) {
	t.Parallel()
	var tooMany strings.Builder
	for i := range maximum.domains + 1 {
		fmt.Fprintf(&tooMany, "%x.a\n", i)
	}
	for name, test := range map[string]struct{ list, reason string }{
		"nothing":          {"", "no domains"},
		"only comments":    {"# ads\n! more\n", "no domains"},
		"only other lines": {"404: Not Found\n", "no domains"},
		"a web page":       {"\n<!DOCTYPE html>\nads.example\n", "web page"},
		"one long line":    {"ads.example\n" + strings.Repeat("x", 2<<20), "too long"},
		"too many domains": {tooMany.String(), "more than 2000000 domains"},
	} {
		if domains, _, err := parse(strings.NewReader(test.list), maximum); err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %d domains, %v", name, len(domains), err)
		}
	}
}
