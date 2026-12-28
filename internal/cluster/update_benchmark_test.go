package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// BenchmarkUpdateToALargeZone applies DNS updates that each give one name of a zone another
// address, as every node does with an entry of the log:
//
//	go test ./internal/cluster -run '^$' -bench UpdateToALargeZone -count 6
func BenchmarkUpdateToALargeZone(b *testing.B) {
	for _, size := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("%d-record-sets", size), func(b *testing.B) { benchmarkUpdate(b, size, false) })
		b.Run(fmt.Sprintf("%d-record-sets-with-reverse-records", size), func(b *testing.B) { benchmarkUpdate(b, size, true) })
	}
}

func benchmarkUpdate(b *testing.B, size int, withReverse bool) {
	state := newState()
	stored, err := json.Marshal(map[string]any{"zones": largeZone(size, withReverse), "update_keys": updatekeys.Snapshot{Keys: []updatekeys.Key{{
		ID: "k", Name: "tool", Algorithm: wire.HMACSHA256, Zones: []string{"home.example"}, SealedSecret: "sealed", SecretVersion: 1,
	}}}})
	if err != nil {
		b.Fatal(err)
	}
	if err := state.Restore(io.NopCloser(bytes.NewReader(stored))); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	index := uint64(0)
	for b.Loop() {
		index++
		// Each update comes after the signature of the one before has expired, so that
		// remembering signatures costs the same in every round.
		received := index * 1000
		host := index * 7919 % uint64(size)
		applied := state.Apply(&raft.Log{Index: index, Data: fmt.Appendf(nil,
			`{"route":"dns-update","time":"2027-01-01T00:00:00Z","update":{"key_id":"k","secret_version":1,"signature":"%d","received":%d,"valid_until":%d,"zone":"home.example.",`+
				`"steps":[{"action":"delete-record-set","name":"host-%d.home.example.","type":"A"},{"action":"add-value","name":"host-%d.home.example.","type":"A","ttl":60,"value":"172.16.%d.%d","id":"new-%d"}]}}`,
			index, received, received+300, host, host, index>>8&0xff, index&0xff, index)}).(result)
		if outcome, _ := applied.change.(zones.Outcome); applied.err != nil || outcome.Code != wire.Success {
			b.Fatalf("the update gives %+v, %v", outcome, applied.err)
		}
	}
}

func largeZone(size int, withReverse bool) zones.Snapshot {
	soa := zones.SOA{PrimaryServer: "home.example", Mailbox: "nobody.invalid"}
	key := owners.Owner{Kind: owners.UpdateKey, Name: "tool"}
	sets := make([]zones.RecordSet, size)
	for i := range sets {
		sets[i] = zones.RecordSet{
			ID: fmt.Sprint("r", i), ZoneID: "z", Name: fmt.Sprintf("host-%d.home.example", i), Type: "A", TTL: 60,
			Values: []string{fmt.Sprintf("10.%d.%d.%d", i>>16&0xff, i>>8&0xff, i&0xff)}, ReverseRecords: withReverse, Owner: key,
		}
	}
	all := zones.Snapshot{{Zone: zones.Zone{ID: "z", Name: "home.example", SOA: soa, Serial: 1}, RecordSets: sets}}
	for _, name := range []string{"10.in-addr.arpa", "16.172.in-addr.arpa"} {
		all = append(all, zones.ZoneSnapshot{Zone: zones.Zone{ID: name, Name: name, SOA: soa, Serial: 1}, RecordSets: []zones.RecordSet{}})
	}
	return all
}
