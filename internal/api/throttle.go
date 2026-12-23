package api

import (
	"net/http"
	"net/netip"
	"time"
)

const (
	freeFailures = 5
	firstDelay   = time.Second
	longestDelay = time.Minute
	forgetAfter  = 15 * time.Minute
	// Anyone with an IPv6 address can usually take others in the same /64.
	clientBitsIPv6 = 64
)

// throttle delays the logins of a client that keeps failing. It counts each
// client by itself, so a stranger's guesses do not keep the emergency admin
// out, and the delay has a limit, so the admin's own mistakes do not either.
// It is not safe for concurrent use.
type throttle map[netip.Prefix]failures

type failures struct {
	count int
	last  time.Time
}

// wait returns how long the client's next login must wait.
func (t throttle) wait(client netip.Prefix) time.Duration {
	failed := t[client]
	if failed.count < freeFailures {
		return 0
	}
	delay := firstDelay
	for i := freeFailures; i < failed.count && delay < longestDelay; i++ {
		delay *= 2
	}
	return max(0, min(delay, longestDelay)-time.Since(failed.last))
}

func (t throttle) failed(client netip.Prefix) {
	for other, failed := range t {
		if time.Since(failed.last) > forgetAfter {
			delete(t, other)
		}
	}
	t[client] = failures{t[client].count + 1, time.Now()}
}

func (t throttle) succeeded(client netip.Prefix) { delete(t, client) }

func clientOf(r *http.Request) netip.Prefix {
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Prefix{}
	}
	address := from.Addr().Unmap().WithZone("")
	bits := address.BitLen()
	if address.Is6() {
		bits = clientBitsIPv6
	}
	client, _ := address.Prefix(bits)
	return client
}
