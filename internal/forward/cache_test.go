package forward

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

func text(t *testing.T, name string, ttl uint32, value string) wire.Record {
	t.Helper()
	data, err := wire.ParseData(wire.TypeTXT, `"`+value+`"`)
	if err != nil {
		t.Fatal(err)
	}
	return wire.Record{Name: wire.Name(name), TTL: ttl, Data: data}
}

func TestCachedTTLsCountDownUntilTheShortestEnds(t *testing.T) {
	t.Parallel()
	record5, record9 := text(t, "a.", 5, "x"), text(t, "b.", 9, "y")
	synctest.Test(t, func(t *testing.T) {
		c := newCache(1 << 20)
		k := key{name: "a.", recordType: wire.TypeTXT}
		c.put(k, wire.Response{Answer: []wire.Record{record5, record9}}, 5)
		for _, step := range []struct {
			wait time.Duration
			ttls []uint32
		}{
			{0, []uint32{5, 9}},
			{999 * time.Millisecond, []uint32{5, 9}},
			{time.Millisecond, []uint32{4, 8}},
			{3999 * time.Millisecond, []uint32{1, 5}},
			{time.Millisecond, nil},
		} {
			time.Sleep(step.wait)
			response, ok := c.get(k)
			var ttls []uint32
			for _, r := range response.Answer {
				ttls = append(ttls, r.TTL)
			}
			if ok != (step.ttls != nil) || fmt.Sprint(ttls) != fmt.Sprint(step.ttls) {
				t.Errorf("after another %s: TTLs %v, want %v", step.wait, ttls, step.ttls)
			}
		}
	})
}

func TestCacheStaysWithinItsLimitAndKeepsWhatIsUsed(t *testing.T) {
	t.Parallel()
	response := wire.Response{Answer: []wire.Record{text(t, "x.", 60, "0123456789")}}
	size := sizeOf(key{name: "00000.", recordType: wire.TypeTXT}, response)
	const fits = 100
	c := newCache(fits * size)
	named := func(i int) key { return key{name: wire.Name(fmt.Sprintf("%05d.", i)), recordType: wire.TypeTXT} }
	for i := range 10_000 {
		c.put(named(i), response, 60)
		if _, ok := c.get(named(0)); !ok {
			t.Fatalf("the entry in use was dropped after %d others", i)
		}
	}
	kept := 0
	for i := range 10_000 {
		if _, ok := c.get(named(i)); ok {
			kept++
		}
	}
	if kept != fits {
		t.Errorf("%d entries are kept, want %d", kept, fits)
	}
}

func TestReplacedAndOversizedEntriesDoNotUseUpTheLimit(t *testing.T) {
	t.Parallel()
	small := wire.Response{Answer: []wire.Record{text(t, "x.", 60, "x")}}
	k, other := key{name: "a."}, key{name: "b."}
	c := newCache(2 * sizeOf(k, small))
	c.put(other, small, 60)
	for range 10 {
		c.put(k, small, 60)
	}
	var many []wire.Record
	for range 100 {
		many = append(many, small.Answer...)
	}
	c.put(key{name: "big."}, wire.Response{Answer: many}, 60)
	for _, k := range []key{k, other} {
		if _, ok := c.get(k); !ok {
			t.Errorf("%s was dropped", k.name)
		}
	}
	if _, ok := c.get(key{name: "big."}); ok {
		t.Error("an entry larger than the cache was kept")
	}
}
