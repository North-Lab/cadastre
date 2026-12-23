package update_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/update"
	"github.com/North-Lab/cadastre/internal/wire"
)

func TestNodeThatCannotReadItsKeysSaysThatItFailed(t *testing.T) {
	t.Parallel()
	node, err := cluster.Open(t.TempDir(), "node-1", nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	var log bytes.Buffer
	updater := update.New(nil, node, slog.New(slog.NewTextHandler(&log, nil)))
	if _, code := updater.Key("dhcp."); code != wire.ServerFailure {
		t.Errorf("before the node is ready, the key gives %s", code)
	}
	if !strings.Contains(log.String(), "a DNS update failed") {
		t.Errorf("the log is %q", log.String())
	}
	if err := node.WaitUntilReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, code := updater.Key("dhcp."); code != wire.BadKey {
		t.Errorf("an unknown key gives %s", code)
	}
}
