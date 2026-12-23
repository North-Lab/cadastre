package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
)

func TestLoginsOfOneAddressAreRecordedOnceAnHour(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var recorded []string
		var failure error
		var logged bytes.Buffer
		logins := loginRecorder{
			record: func(origin audit.Origin) error {
				if failure == nil {
					recorded = append(recorded, origin.Client)
				}
				return failure
			},
			log: slog.New(slog.NewTextHandler(&logged, nil)), recorded: map[netip.Addr]time.Time{},
		}
		logIn := func(client string) { logins.loggedIn(netip.MustParseAddr(client), audit.Origin{Client: client}) }
		require := func(when string, want ...string) {
			t.Helper()
			if !slices.Equal(recorded, want) {
				t.Errorf("%s the logins are from %q, want %q", when, recorded, want)
			}
		}

		failure = errors.New("no quorum")
		logIn("192.0.2.1")
		if !strings.Contains(logged.String(), "no quorum") {
			t.Errorf("the log does not have the login that was not recorded: %q", logged.String())
		}
		failure = nil
		logIn("192.0.2.1")
		logIn("192.0.2.2")
		require("after a failure", "192.0.2.1", "192.0.2.2")
		for range 59 {
			time.Sleep(time.Minute)
			logIn("192.0.2.1")
		}
		require("within the hour", "192.0.2.1", "192.0.2.2")
		time.Sleep(time.Minute)
		logIn("192.0.2.1")
		require("after an hour", "192.0.2.1", "192.0.2.2", "192.0.2.1")
	})
}
