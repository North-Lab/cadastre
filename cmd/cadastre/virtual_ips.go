package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"

	"github.com/North-Lab/cadastre/internal/query"
	"github.com/North-Lab/cadastre/internal/wire"
)

// dnsService is how this node answers DNS, on its own addresses and on virtual IPs.
type dnsService struct {
	log       *slog.Logger
	listeners []*wire.Listener
	// handlers are there once the node has loaded its state.
	handlers     wire.Handlers
	onVirtualIPs sync.WaitGroup
}

// selfCheckAddresses are where the node can reach its own listeners.
func (s *dnsService) selfCheckAddresses() []netip.AddrPort {
	var addresses []netip.AddrPort
	for _, listener := range s.listeners {
		address := listener.AddrPort()
		// A listener for all IPv6 addresses is one for IPv4 too, and a machine can be
		// without IPv6.
		if address.Addr().IsUnspecified() {
			address = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), address.Port())
		}
		addresses = append(addresses, address)
	}
	return addresses
}

func checkSelf(ctx context.Context, server netip.AddrPort) error {
	client := wire.NewClient(wire.Server{Address: server, Protocol: wire.Plain})
	response, err := client.Exchange(ctx, wire.Query{Name: query.SelfCheck, Type: wire.TypeA})
	if err == nil && response.Code == wire.ServerFailure {
		err = fmt.Errorf("the answer is %s", response.Code)
	}
	return err
}

// serveAlso answers on an address that the machine has just got, at every port that
// no listener has for all addresses. After stop, serving ends once every query has
// its answer.
func (s *dnsService) serveAlso(ctx context.Context, address netip.Addr) (servers []netip.AddrPort, stop func(), err error) {
	ctx, stop = context.WithCancel(ctx)
	for _, port := range portsWithout(address, s.listeners) {
		server := netip.AddrPortFrom(address, port)
		listener, err := wire.Listen(server)
		if err != nil {
			stop()
			return nil, nil, fmt.Errorf("answering DNS on the virtual IP: %w", err)
		}
		servers = append(servers, server)
		s.onVirtualIPs.Go(func() {
			// The health check notices when it stops by itself.
			if err := listener.Serve(ctx, s.handlers, s.log); err != nil {
				s.log.Error("DNS on the virtual IP stopped", "address", server, "error", err)
			}
		})
	}
	return servers, stop, nil
}

// portsWithout are the ports of the listeners at which none of them covers the address.
func portsWithout(address netip.Addr, listeners []*wire.Listener) (ports []uint16) {
	covers := func(l *wire.Listener, port uint16) bool {
		at := l.AddrPort()
		return at.Port() == port && (at.Addr() == netip.IPv6Unspecified() || at.Addr() == netip.IPv4Unspecified() && address.Is4())
	}
	for _, listener := range listeners {
		port := listener.AddrPort().Port()
		if !slices.Contains(ports, port) && !slices.ContainsFunc(listeners, func(l *wire.Listener) bool { return covers(l, port) }) {
			ports = append(ports, port)
		}
	}
	return ports
}
