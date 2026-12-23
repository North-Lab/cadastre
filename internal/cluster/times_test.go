package cluster

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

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
				apply := func(change string, mayBeRefused bool) {
					index, _ := state.progress.now()
					applied := state.Apply(&raft.Log{Index: index + 1, Data: []byte(change)}).(result)
					if err := state.unreadable(); err != nil {
						t.Fatalf("%s: %v", change, err)
					}
					// A state without the object would compare less than this test is for.
					if applied.err != nil && !mayBeRefused {
						t.Fatalf("%s: %v", change, applied.err)
					}
				}
				// A join token without an end is no change that a node can read.
				tokenEnd := end.text
				if tokenEnd == "0001-01-01T00:00:00Z" {
					tokenEnd = "0001-01-01T00:00:02Z"
				}
				// A join token that is over lets nobody in.
				isOver := !parsed(t, tokenEnd).After(parsed(t, now.text))
				apply(strings.NewReplacer("NOW", now.text, "CERTIFICATE", base64.StdEncoding.EncodeToString(certificate)).Replace(
					`{"time":"NOW","nodes":{"operation":"create-cluster-ca","node":{"id":"node-1","number":0,"joined_at":"NOW"},"authority":{"certificate":"CERTIFICATE","sealed_key":"b25l"}}}`), false)
				for _, id := range []string{"0-first", "zz-last"} {
					filled := strings.NewReplacer("NOW", now.text, "TOKEN_END", tokenEnd, "END", end.text, "ID", id,
						"RECEIVED", strconv.FormatInt(now.unix, 10), "VALID_UNTIL", strconv.FormatInt(end.unix, 10))
					for _, change := range []string{
						`"identity":{"operation":"create-session","at":"NOW","session":{"id":"ID","issuer":"https://id.example.com/","subject":"ID","client_id":"cadastre","groups":["family"],"expires_at":"END","hash":"ID"}}`,
						`"api_tokens":{"operation":"create-token","token":{"id":"ID","name":"ID","role":"admin","expires_at":"END","hash":"ID"}}`,
						`"nodes":{"operation":"create-join-token","join_token":{"id":"ID","hash":"ID","expires_at":"TOKEN_END"}}`,
						`"nodes":{"operation":"create-join-token","join_token":{"id":"used","hash":"used","expires_at":"TOKEN_END"}}`,
						`"nodes":{"operation":"join-node","node":{"id":"ID","number":0,"joined_at":"NOW","reads":{"format":1,"count":1}},"join_token":{"id":"","hash":"used","expires_at":"TOKEN_END"}}`,
						`"login":{}`,
					} {
						apply(filled.Replace(`{"writer":{"kind":"emergency-admin","name":"admin"},"route":"api","time":"NOW",`+change+`}`), isOver && strings.Contains(change, `"join-node"`))
					}
					apply(filled.Replace(`{"route":"dns-update","time":"NOW","update":{"key_id":"k3","secret_version":2,"signature":"ID","received":RECEIVED,"valid_until":VALID_UNTIL,"zone":"home.example.","steps":[]}}`), false)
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

func parsed(t *testing.T, text string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// Only the hashes of sessions differ for certain. Nodes that ordered those with one ID by
// chance would end different ones of a person who has too many.
func TestNodesKeepTheSameSessionsWhenTheyHaveOneID(t *testing.T) {
	t.Parallel()
	saved, err := os.ReadFile("testdata/log.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	log := bytes.TrimSpace(saved)
	for i := range 15 {
		log = fmt.Appendf(log, "\n"+`{"writer":{"kind":"emergency-admin","name":"admin"},"identity":{"operation":"create-session","at":"2027-01-30T16:00:00Z","session":{"id":"same","issuer":"https://id.example.com/","subject":"u9","client_id":"cadastre","groups":[],"expires_at":"2027-01-31T00:00:00Z","hash":"same-%02d"}}}`, i)
	}
	one, other := replay(t, log), replay(t, log)
	want, err := json.Marshal(one.identity.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(other.identity.Snapshot()); err != nil || !bytes.Equal(got, want) {
		t.Errorf("one node has the sessions\n%s\nand another\n%s, %v", want, got, err)
	}
	first, err := one.identity.Session("same")
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if again, err := other.identity.Session("same"); err != nil || again.Hash != first.Hash {
			t.Fatalf("one node finds the session %q by its ID, and another %q, %v", first.Hash, again.Hash, err)
		}
	}
}
