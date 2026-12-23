package forward

import (
	"container/list"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

// key is what makes two questions the same one. The DO and CD flags are part
// of it, because the answers to them differ (RFC 4035, section 4.7, and RFC
// 6840, section 5.9).
type key struct {
	name                     wire.Name
	recordType               wire.Type
	dnssec, checkingDisabled bool
}

// String is another text for every other key.
func (k key) String() string {
	return fmt.Sprintf("%d %t %t %s", k.recordType, k.dnssec, k.checkingDisabled, k.name)
}

func keyOf(q wire.Query) key { return key{q.Name.Key(), q.Type, q.DNSSEC, q.CheckingDisabled} }

// anyType is the type in the key of a name that does not exist, which is true
// for every type (RFC 2308, section 5).
const anyType wire.Type = 0

func (k key) forEveryType() key {
	k.recordType = anyType
	return k
}

// cache drops the entries that were unused for longest when it is full. Its
// limit is in bytes, about as many as the entries take in memory.
type cache struct {
	mu      sync.Mutex
	limit   int
	size    int
	entries map[key]*list.Element
	// recent has the entry that was used last in front.
	recent *list.List
}

type entry struct {
	key      key
	response wire.Response
	size     int
	stored   time.Time
	lifetime time.Duration
}

func newCache(limit int) *cache {
	return &cache{limit: limit, entries: map[key]*list.Element{}, recent: list.New()}
}

// get returns a response with what is left of its TTLs.
func (c *cache) get(k key) (wire.Response, bool) {
	c.mu.Lock()
	element, ok := c.entries[k]
	if !ok {
		c.mu.Unlock()
		return wire.Response{}, false
	}
	e := element.Value.(*entry)
	age := time.Since(e.stored)
	if age >= e.lifetime {
		c.remove(element)
		c.mu.Unlock()
		return wire.Response{}, false
	}
	c.recent.MoveToFront(element)
	c.mu.Unlock()

	response := e.response
	response.Answer = aged(response.Answer, age)
	response.Authority = aged(response.Authority, age)
	return response, true
}

func aged(records []wire.Record, age time.Duration) []wire.Record {
	records = slices.Clone(records)
	for i := range records {
		records[i].TTL -= uint32(age / time.Second)
	}
	return records
}

// put keeps a response for a number of seconds, which no TTL in it is below.
func (c *cache) put(k key, response wire.Response, seconds uint32) {
	size := sizeOf(k, response)
	if size > c.limit || seconds == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[k]; ok {
		c.remove(old)
	}
	c.entries[k] = c.recent.PushFront(&entry{k, response, size, time.Now(), time.Duration(seconds) * time.Second})
	for c.size += size; c.size > c.limit; {
		c.remove(c.recent.Back())
	}
}

func (c *cache) remove(element *list.Element) {
	e := c.recent.Remove(element).(*entry)
	delete(c.entries, e.key)
	c.size -= e.size
}

func sizeOf(k key, response wire.Response) int {
	// Measured, and rounded up.
	const perEntry, perRecord = 500, 100
	size := perEntry + len(k.name)
	for _, section := range [][]wire.Record{response.Answer, response.Authority} {
		for _, r := range section {
			size += perRecord + r.MemorySize()
		}
	}
	return size
}
