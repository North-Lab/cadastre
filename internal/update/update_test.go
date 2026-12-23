package update_test

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/sealed"
	"github.com/North-Lab/cadastre/internal/update"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestNodeThatCannotReadItsKeysSaysThatItFailed(t *testing.T) {
	t.Parallel()
	node, err := cluster.Open(cluster.Options{DataDir: t.TempDir(), ID: "node-1", Secrets: nil, Events: events.NewStream(), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	var log bytes.Buffer
	updater := update.New(nil, node, slog.New(slog.NewJSONHandler(&log, nil)))
	if _, code := updater.Key("dhcp\r\x7f."); code != wire.ServerFailure {
		t.Errorf("before the node is ready, the key gives %s", code)
	}
	if code := updater.Update(wire.Update{KeyName: "dhcp.", Signature: "aa", Zone: "home.example."}); code != wire.ServerFailure {
		t.Errorf("before the node is ready, an update gives %s", code)
	}
	if !strings.Contains(log.String(), `"msg":"a DNS update failed","key":"dhcp\\013\\127."`) {
		t.Errorf("the log is %q", log.String())
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, code := updater.Key("dhcp."); code != wire.BadKey {
		t.Errorf("an unknown key gives %s", code)
	}
}

// Anyone who saw a signed message can send it again.
func TestCopiesOfARefusedMessageDoNotFillTheLog(t *testing.T) {
	t.Parallel()
	secrets, err := sealed.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	node, err := cluster.Open(cluster.Options{DataDir: t.TempDir(), ID: "node-1", Secrets: secrets, Events: events.NewStream(), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := node.ChangeUpdateKeys(audit.Origin{Writer: owners.Owner{Kind: owners.APIToken, Name: "tool"}}, updatekeys.Change{
		Operation: updatekeys.CreateKey,
		Key:       &updatekeys.Key{ID: "k", Name: "dhcp", Algorithm: wire.HMACSHA256, Zones: []string{"home.example"}},
	}, base64.StdEncoding.EncodeToString(make([]byte, 32))); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		step        wire.Step
		first, next wire.Code
		wantLogged  int
	}{
		"could never be made": {wire.Step{Action: wire.AddValue, Name: "home.example.", Type: wire.TypeSOA}, wire.Refused, wire.Refused, 1},
		// The first is logged as every new refusal is, and then one of the copies.
		"refused by the state": {wire.Step{Action: wire.DeleteName, Name: "a.home.example."}, wire.NotAuthoritative, wire.BadTime, 2},
	} {
		var log bytes.Buffer
		updater := update.New(nil, node, slog.New(slog.NewTextHandler(&log, nil)))
		key, code := updater.Key("dhcp.")
		if code != wire.Success {
			t.Fatalf("the key gives %s", code)
		}
		message := wire.Update{
			KeyName: "dhcp.", Key: key, Signature: name, ValidUntil: time.Now().Add(time.Minute), Zone: "home.example.", Steps: []wire.Step{test.step},
		}
		want := test.first
		for range 4 {
			if got := updater.Update(message); got != want {
				t.Errorf("%s: a copy gave %s, want %s", name, got, want)
			}
			want = test.next
		}
		if got := strings.Count(log.String(), "a DNS update was refused"); got != test.wantLogged {
			t.Errorf("%s: %d refusals were logged, want %d: %s", name, got, test.wantLogged, log.String())
		}
	}
}
