package test

import (
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/North-Lab/cadastre/internal/harness"
)

// asks sends one question from the LAN's client, and reports whether an answer came.
func asks(t *testing.T, lan *harness.LAN, server string, patience time.Duration) bool {
	t.Helper()
	connection, err := lan.Dial(t.Context(), "udp", server)
	if err != nil {
		return false
	}
	defer connection.Close()
	message := dnsmessage.Message{Header: dnsmessage.Header{ID: 7}, Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName("www.home.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}}}
	packet, err := message.Pack()
	if err != nil {
		t.Fatal(err)
	}
	connection.SetDeadline(time.Now().Add(patience))
	if _, err := connection.Write(packet); err != nil {
		return false
	}
	answer := make([]byte, 512)
	n, err := connection.Read(answer)
	return err == nil && message.Unpack(answer[:n]) == nil && message.Response
}

func TestNodesInNamespaces(t *testing.T) {
	t.Parallel()
	lan := harness.NewLAN(t)
	first := harness.Start(t, lan.NewConfig(1))
	harness.StartJoined(t, lan.NewConfig(2), first)
	for _, server := range []string{"10.77.0.1:53", "10.77.0.2:53", "[fd77::1]:53"} {
		if !asks(t, lan, server, 2*time.Second) {
			t.Errorf("no answer from %s", server)
		}
	}
}
