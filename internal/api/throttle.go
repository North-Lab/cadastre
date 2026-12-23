package api

import (
	"math"
	"net/netip"
	"strconv"
	"time"
)

const (
	freeFailures = 5
	firstDelay   = time.Second
	longestDelay = time.Minute
	forgetAfter  = 15 * time.Minute
)

// throttle delays the logins of a client that keeps failing. It counts each
// client by itself, so a stranger's guesses do not keep the emergency admin
// out, and the delay has a limit, so the admin's own mistakes do not either.
// It is not safe for concurrent use.
type throttle map[netip.Addr]failures

type failures struct {
	count int
	last  time.Time
}

// wait returns how long the client's next login must wait.
func (t throttle) wait(client netip.Addr) time.Duration {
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

func (t throttle) failed(client netip.Addr) {
	for other, failed := range t {
		if time.Since(failed.last) > forgetAfter {
			delete(t, other)
		}
	}
	t[client] = failures{t[client].count + 1, time.Now()}
}

func (t throttle) succeeded(client netip.Addr) { delete(t, client) }

// clientOf keeps every IPv6 address apart, although one device can have many in
// its /64. A whole network is often one /64, and counting it as one client
// would let any device in it keep the emergency admin out. Checking one
// password at a time still limits a device that changes its address.
func clientOf(remoteAddress string) netip.Addr {
	from, _ := netip.ParseAddrPort(remoteAddress)
	return from.Addr().Unmap()
}

func retryAfter(wait time.Duration) string { return strconv.Itoa(int(math.Ceil(wait.Seconds()))) }
