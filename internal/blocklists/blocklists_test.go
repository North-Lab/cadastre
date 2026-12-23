package blocklists

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/North-Lab/cadastre/internal/filtering"
)

// host answers every request with what a test sets, and keeps when they came.
type host struct {
	mu       sync.Mutex
	body     string
	down     bool
	requests []time.Time
}

func (h *host) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, time.Now())
	if h.down {
		return nil, errors.New("the host is down")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(h.body)), Request: r}, nil
}

func (h *host) set(body string, down bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.body, h.down = body, down
}

func (h *host) took(since time.Time) []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	var after []time.Duration
	for _, r := range h.requests {
		after = append(after, r.Sub(since))
	}
	return after
}

// subscriptions never change.
type subscriptions []filtering.Blocklist

func (s subscriptions) Subscriptions() ([]filtering.Blocklist, <-chan struct{}) { return s, nil }

func start(t *testing.T, dir string, from http.RoundTripper, lists ...filtering.Blocklist) *Keeper {
	t.Helper()
	k := New(dir, from, slog.New(slog.DiscardHandler))
	if err := k.Start(t.Context(), subscriptions(lists)); err != nil {
		t.Fatal(err)
	}
	return k
}

var ads = filtering.Blocklist{ID: "l", Name: "ads", URL: "https://lists.example/ads"}

func TestListsAreCheckedEverySixHoursAndSoonerAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		h := &host{down: true}
		k := start(t, t.TempDir(), h, ads)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if len(k.Domains("l")) != 0 || !strings.Contains(k.Status(ads).LastError, "the host is down") {
			t.Errorf("while the host is down, the status is %+v", k.Status(ads))
		}
		h.set("ads.example\n", false)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if !k.Domains("l").Cover("x.ads.example.") || k.Status(ads).LastError != "" {
			t.Errorf("after it is back, the status is %+v", k.Status(ads))
		}
		h.set("other.example\n", false)
		time.Sleep(6 * time.Hour)
		synctest.Wait()
		if !k.Domains("l").Cover("other.example.") || k.Domains("l").Cover("ads.example.") {
			t.Error("the new version is not in use")
		}
		h.set("", true)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if !k.Domains("l").Cover("other.example.") {
			t.Error("the last good copy is not in use any more")
		}

		const minute, hour = time.Minute, time.Hour
		want := []time.Duration{0, minute, 3 * minute, 7 * minute, 6*hour + 7*minute, 12*hour + 7*minute, 12*hour + 8*minute}
		got := h.took(started)
		if len(got) < len(want) {
			t.Fatalf("requests came after %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("requests came after %v, want %v", got, want)
				break
			}
		}
		if last := len(got) - 1; got[last]-got[last-1] != hour {
			t.Errorf("after many failures, it waits %s", got[last]-got[last-1])
		}
	})
}

func TestDamagedCopyIsDownloadedAgain(t *testing.T) {
	good := func() []byte {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			start(t, dir, &host{body: "ads.example\nother.example\n"}, ads)
			synctest.Wait()
		})
		content, err := os.ReadFile(filepath.Join(dir, "l.list"))
		if err != nil {
			t.Fatal(err)
		}
		return content
	}()
	for name, test := range map[string]struct {
		content []byte
		loads   bool
	}{
		"whole":     {good, true},
		"cut short": {good[:len(good)-5], false},
		"no lines":  {good[:bytes.IndexByte(good, '\n')], false},
		"no header": {[]byte("ads.example.\n"), false},
		"empty":     {nil, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range map[string][]byte{"l.list": test.content, "gone.list": good, "left.tmp": good} {
				if err := os.WriteFile(filepath.Join(dir, file), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := &host{down: true}
			k := start(t, dir, h, ads)
			if got := len(k.Domains("l")) == 2; got != test.loads {
				t.Errorf("%s: loaded %v", name, k.Domains("l"))
			}
			synctest.Wait()
			h.set("new.example\nother.example\n", false)
			time.Sleep(time.Minute)
			synctest.Wait()
			if !k.Domains("l").Cover("new.example.") {
				t.Errorf("%s: the status is %+v", name, k.Status(ads))
			}
			if left, err := filepath.Glob(filepath.Join(dir, "*")); err != nil || len(left) != 1 {
				t.Errorf("%s: the directory has %q, %v", name, left, err)
			}
		})
	}
}

// stalled answers no request until it is cancelled, but any for another path.
type stalled struct{ host }

func (s *stalled) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != ads.URL[len("https://lists.example"):] {
		return s.host.RoundTrip(r)
	}
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestWaitingForAnUpdateEndsWithTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := start(t, t.TempDir(), &stalled{}, ads)
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		started := time.Now()
		if err := k.Update(ctx, ads.ID); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != 30*time.Second {
			t.Errorf("after %s: %v", time.Since(started), err)
		}
	})
}

// changing is a subscription whose URL changes once.
type changing struct {
	mu      sync.Mutex
	list    filtering.Blocklist
	changed chan struct{}
}

func (c *changing) Subscriptions() ([]filtering.Blocklist, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []filtering.Blocklist{c.list}, c.changed
}

func (c *changing) moveTo(url string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list.URL = url
	close(c.changed)
	c.changed = nil
}

func TestUpdateGoesOnWithTheNewURLWhenItChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := New(t.TempDir(), &stalled{host{body: "ads.example\n"}}, slog.New(slog.DiscardHandler))
		source := &changing{list: ads, changed: make(chan struct{})}
		if err := k.Start(t.Context(), source); err != nil {
			t.Fatal(err)
		}
		updated := make(chan error)
		go func() { updated <- k.Update(t.Context(), ads.ID) }()
		synctest.Wait()
		source.moveTo("https://lists.example/other")
		if err := <-updated; err != nil {
			t.Error(err)
		}
		if got := k.Status(ads); got.Domains != 1 || got.LastError != "" || got.CheckedAt.IsZero() {
			t.Errorf("the status is %+v", got)
		}
	})
}
