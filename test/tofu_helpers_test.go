package test

import (
	"crypto/tls"
	"encoding/json"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

func describe(value any) string {
	text, _ := json.Marshal(value)
	return string(text)
}

// serverTLS lets another server use the node's certificate.
func serverTLS(t *testing.T, node *harness.Node) *tls.Config {
	t.Helper()
	certificate, err := tls.LoadX509KeyPair(node.Config.Path("tls.crt"), node.Config.Path("tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{certificate}}
}
