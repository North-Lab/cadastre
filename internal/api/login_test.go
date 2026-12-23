package api_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/North-Lab/cadastre/internal/api"
	"github.com/North-Lab/cadastre/internal/cluster"
)

const attacker = "192.0.2.66:1234"

// logIn returns the status and, for a login that was not checked, how long to wait.
type logIn func(from, password string) (int, time.Duration)

func newLogin(t *testing.T) logIn {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	handler := api.New(api.Options{Node: &cluster.Node{}, EmergencyAdminHash: string(hash), Log: slog.New(slog.DiscardHandler)})
	return func(from, password string) (int, time.Duration) {
		request := httptest.NewRequest(http.MethodGet, "/v1/unknown", nil)
		request.RemoteAddr = from
		request.SetBasicAuth("admin", password)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusTooManyRequests {
			return response.Code, 0
		}
		seconds, err := strconv.Atoi(response.Header().Get("Retry-After"))
		if err != nil || seconds < 1 {
			t.Errorf("Retry-After is %q", response.Header().Get("Retry-After"))
		}
		return response.Code, time.Duration(seconds) * time.Second
	}
}

// The router answers 404 to someone who is logged in.
const loggedIn = http.StatusNotFound

func TestFailedLoginsWaitLongerAndLongerButNeverForGood(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		login := newLogin(t)
		var waits []time.Duration
		start := time.Now()
		const maxGuesses = 75
		guesses := 0
		for time.Since(start) < time.Hour && guesses <= maxGuesses {
			code, wait := login(attacker, "guess")
			switch code {
			case http.StatusUnauthorized:
				guesses++
			case http.StatusTooManyRequests:
				waits = append(waits, wait)
				time.Sleep(wait)
			default:
				t.Fatalf("a wrong password got %d", code)
			}
		}
		if guesses > maxGuesses {
			t.Errorf("%d passwords were checked in an hour", guesses)
		}
		want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second}
		for len(want) < len(waits) {
			want = append(want, time.Minute)
		}
		if !slices.Equal(waits, want) {
			t.Errorf("the waits are %v, want %v", waits, want)
		}

		login(attacker, "guess")
		code, wait := login(attacker, "password")
		if code != http.StatusTooManyRequests {
			t.Errorf("during a wait the right password got %d, which tells an attacker that it is right", code)
		}
		time.Sleep(wait)
		if code, _ := login(attacker, "password"); code != loggedIn {
			t.Errorf("after the wait the right password got %d", code)
		}
		for range 5 {
			if code, _ := login(attacker, "guess"); code != http.StatusUnauthorized {
				t.Errorf("after a login a wrong password got %d", code)
			}
		}
	})
}

func TestFailedLoginsDelayOnlyTheirOwnAddress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		login := newLogin(t)
		for range 10 {
			login(attacker, "guess")
			login("[2001:db8:0:1::66]:1234", "guess")
			login("[fe80::66%eth0]:1234", "guess")
		}
		for from, want := range map[string]int{
			"192.0.2.66:999":          http.StatusTooManyRequests,
			"[::ffff:192.0.2.66]:999": http.StatusTooManyRequests,
			"[2001:db8:0:1::66]:999":  http.StatusTooManyRequests,
			"[2001:db8:0:1::67]:999":  loggedIn,
			"[fe80::66%eth0]:999":     http.StatusTooManyRequests,
			"[fe80::66%eth1]:999":     loggedIn,
			"192.0.2.67:1234":         loggedIn,
		} {
			if code, _ := login(from, "password"); code != want {
				t.Errorf("the right password from %s got %d, want %d", from, code, want)
			}
		}
	})
}

func TestLoginsAtTheSameTimeDoNotAvoidTheDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		login := newLogin(t)
		var checked, delayed int
		var mu sync.Mutex
		var all sync.WaitGroup
		for range 50 {
			all.Go(func() {
				code, _ := login(attacker, "guess")
				mu.Lock()
				defer mu.Unlock()
				if code == http.StatusUnauthorized {
					checked++
				} else {
					delayed++
				}
			})
		}
		all.Wait()
		if checked > 5 || delayed < 45 {
			t.Errorf("%d passwords were checked and %d were not", checked, delayed)
		}
	})
}

func TestOldFailuresAreForgotten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		login := newLogin(t)
		for range 5 {
			login(attacker, "guess")
		}
		time.Sleep(time.Hour)
		for range 5 {
			if code, _ := login(attacker, "guess"); code != http.StatusUnauthorized {
				t.Errorf("a wrong password an hour later got %d", code)
			}
		}
	})
}
