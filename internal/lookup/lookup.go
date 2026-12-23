// Package lookup makes the connections that a node needs for itself, such as to
// a blocklist's host, with the addresses that its own resolver gives. So they do
// not depend on the resolver of the machine, which can be this same node.
package lookup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

const connectTimeout = 5 * time.Second

// Transport returns the default transport, except that answer resolves the names.
func Transport(answer wire.Handler) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer(answer).dial
	return transport
}

type dialer wire.Handler

// dial tries every address of the host in turn.
func (d dialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.addressesOf(ctx, host)
	if err != nil {
		return nil, err
	}
	var failures error
	for _, a := range addresses {
		connection, err := (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, network, net.JoinHostPort(a.String(), port))
		if err == nil {
			return connection, nil
		}
		failures = errors.Join(failures, err)
	}
	return nil, failures
}

// addressesOf has the IPv4 ones first, because a network without IPv6 is more
// common than one without IPv4.
func (d dialer) addressesOf(ctx context.Context, host string) ([]netip.Addr, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{address}, nil
	}
	name, err := wire.ParseName(host)
	if err != nil {
		return nil, err
	}
	if _, below := name.Key().LabelsBelow("localhost."); below {
		return []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()}, nil
	}
	types := []wire.Type{wire.TypeA, wire.TypeAAAA}
	answers := make([]chan wire.Response, len(types))
	for i, t := range types {
		answers[i] = make(chan wire.Response, 1)
		go func() { answers[i] <- d(wire.Query{Name: name, Type: t, RecursionDesired: true}) }()
	}
	var addresses []netip.Addr
	code := wire.Success
	for i := range types {
		select {
		case response := <-answers[i]:
			if response.Code != wire.Success {
				code = response.Code
			}
			for _, r := range response.Answer {
				if address, ok := r.Data.Address(); ok {
					addresses = append(addresses, address)
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(addresses) == 0 {
		if code == wire.Success {
			return nil, fmt.Errorf("%s has no address", host)
		}
		return nil, fmt.Errorf("%s has no address: Cadastre's own resolver answers %s", host, code)
	}
	return addresses, nil
}
