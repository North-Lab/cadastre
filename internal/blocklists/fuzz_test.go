package blocklists

import (
	"bytes"
	"maps"
	"runtime"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/fuzztest"
)

// So small that short inputs reach every limit.
var small = limits{fileSize: 4 << 10, domains: 16, line: 512}

// memoryForSmall is what reading any file within those limits may allocate in all,
// garbage included. A line full of short names takes most of it.
const memoryForSmall = 2 << 20

func FuzzList(f *testing.F) {
	for _, test := range listsOfEveryForm {
		f.Add([]byte(test.list))
	}
	for _, list := range []string{
		"", "<html>", "# ads\n! more\n", "\ufeff\ufeffads.example", "\xff\xfe\x00", "::ffff:127.0.0.1 ads.example", "||\\046.example^", "0.0.0.0 #",
		"0.0.0.0" + strings.Repeat(" a.b", 100) + "\n",
		strings.Repeat("0.0.0.0"+strings.Repeat(" a.b", 100)+"\n", 9),
		strings.Repeat("a.b.c.d.e\n", 408),
		strings.Repeat("a.example\n", 410),
		strings.Repeat("x", small.line+1),
		"a.b\nb.b\nc.b\nd.b\ne.b\nf.b\ng.b\nh.b\ni.b\nj.b\nk.b\nl.b\nm.b\nn.b\no.b\np.b\nq.b\n",
	} {
		f.Add([]byte(list))
	}
	f.Fuzz(func(t *testing.T, list []byte) {
		fuzztest.EndIfHung(t)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var file bytes.Buffer
		_, err := saveBody(&file, bytes.NewReader(list), small)
		var domains filtering.Domains
		var skipped int
		if err == nil {
			domains, skipped, err = parse(&file, small)
		}
		runtime.ReadMemStats(&after)
		if took := after.TotalAlloc - before.TotalAlloc; took > memoryForSmall {
			t.Errorf("%d bytes took %d bytes of memory", len(list), took)
		}
		if err != nil {
			if domains != nil {
				t.Errorf("a refused list has %d domains", len(domains))
			}
			return
		}
		if int64(len(list)) > small.fileSize || len(domains) == 0 || len(domains) > small.domains {
			t.Fatalf("a list of %d bytes with %d domains was accepted", len(list), len(domains))
		}
		if lines := bytes.Count(list, []byte("\n")) + 1; skipped > lines {
			t.Errorf("%d of %d lines were skipped", skipped, lines)
		}
		for form, around := range map[string][2]string{"plain domains": {"", "\n"}, "hosts file": {"0.0.0.0 ", "\n"}, "adblock rules": {"||", "^\n"}} {
			var same strings.Builder
			for name := range domains {
				same.WriteString(around[0] + strings.TrimSuffix(string(name), ".") + around[1])
			}
			got, skipped, err := parse(strings.NewReader(same.String()), small)
			if err != nil || skipped != 0 || !maps.Equal(got, domains) {
				t.Errorf("as %s, %v is %v, %d skipped, %v", form, domains, got, skipped, err)
			}
		}
	})
}
