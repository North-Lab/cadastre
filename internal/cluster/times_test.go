package cluster

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/North-Lab/cadastre/internal/link"
)

// Every change that has a time gets each of these, because a node may not take any time
// for a missing one, or for one that is over.
func TestStateIsTheSameAfterARestartWhateverTheTimesOfAChangeAre(t *testing.T) {
	t.Parallel()
	saved, err := os.ReadFile("testdata/log.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	certificate, _, err := link.NewAuthority()
	if err != nil {
		t.Fatal(err)
	}
	times := []struct {
		text string
		unix int64
	}{
		{"0000-01-01T00:00:00Z", -62167219200}, {"0001-01-01T00:00:00Z", -62135596800}, {"0001-01-01T00:00:01Z", -62135596799},
		{"2027-02-01T00:00:00.5+14:00", 1801389600}, {"9999-12-31T23:59:59.999999999Z", 253402300799},
	}
	for _, now := range times {
		for _, end := range times {
			t.Run(now.text+" until "+end.text, func(t *testing.T) {
				t.Parallel()
				state := replay(t, saved)
				apply := func(change string) {
					index, _ := state.progress.now()
					state.Apply(&raft.Log{Index: index + 1, Data: []byte(change)})
					if err := state.unreadable(); err != nil {
						t.Fatalf("%s: %v", change, err)
					}
				}
				apply(fmt.Sprintf(`{"time":%q,"nodes":{"operation":"create-cluster-ca","node":{"id":"node-1","number":0,"joined_at":%[1]q},"authority":{"certificate":%q,"sealed_key":"b25l"}}}`,
					now.text, base64.StdEncoding.EncodeToString(certificate)))
				// A join token without an end is no change that a node can read.
				tokenEnd := end.text
				if tokenEnd == "0001-01-01T00:00:00Z" {
					tokenEnd = "0001-01-01T00:00:02Z"
				}
				for _, id := range []string{"0-first", "zz-last"} {
					for _, change := range []string{
						`"identity":{"operation":"create-session","at":%[1]q,"session":{"id":%[3]q,"issuer":"https://id.example.com/","subject":%[3]q,"client_id":"cadastre","groups":["family"],"expires_at":%[2]q,"hash":%[3]q}}`,
						`"api_tokens":{"operation":"create-token","token":{"id":%[3]q,"name":%[3]q,"role":"admin","expires_at":%[2]q,"hash":%[3]q}}`,
						`"nodes":{"operation":"create-join-token","join_token":{"id":%[3]q,"hash":%[3]q,"expires_at":%[4]q}}`,
						`"nodes":{"operation":"create-join-token","join_token":{"id":"used","hash":"used","expires_at":%[4]q}}`,
						`"nodes":{"operation":"join-node","node":{"id":%[3]q,"number":0,"joined_at":%[1]q},"join_token":{"id":"","hash":"used","expires_at":%[4]q}}`,
						`"login":{}`,
					} {
						apply(fmt.Sprintf(`{"writer":{"kind":"emergency-admin","name":"admin"},"route":"api","time":%[1]q,`+change+`}`, now.text, end.text, id, tokenEnd))
					}
					apply(fmt.Sprintf(`{"route":"dns-update","time":%q,"update":{"key_id":"k3","secret_version":2,"signature":%q,"received":%d,"valid_until":%d,"zone":"home.example.","steps":[]}}`,
						now.text, id, now.unix, end.unix))
				}
				before, err := json.Marshal(state.current())
				if err != nil {
					t.Fatal(err)
				}
				restarted := newState()
				if err := restarted.Restore(io.NopCloser(bytes.NewReader(before))); err != nil {
					t.Fatal(err)
				}
				after, err := json.Marshal(restarted.current())
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Errorf("the state is\n%s\nand after a restart\n%s", before, after)
				}
			})
		}
	}
}
