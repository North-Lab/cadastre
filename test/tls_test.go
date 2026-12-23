package test

import (
	"crypto/tls"
	"net/http"
	"os"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestAPIAnswersOnlyOverTLS(t *testing.T) {
	t.Parallel()
	node := harness.Start(t, harness.NewConfig(t))
	response, err := http.Get("http://" + node.Address + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain HTTP answered %s", response.Status)
	}
}

func TestReplacedCertificateIsUsedWithoutARestart(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	node := harness.Start(t, config)
	if got := servedName(t, node); got != "cadastre.test" {
		t.Fatalf("serving the certificate of %q", got)
	}

	config.WriteCertificate(t, "renewed.test")
	if got := servedName(t, node); got != "renewed.test" {
		t.Fatalf("serving the certificate of %q after it was replaced", got)
	}
}

func TestUnusableReplacementKeepsTheLastGoodCertificate(t *testing.T) {
	t.Parallel()
	config := harness.NewConfig(t)
	node := harness.Start(t, config)

	config.WriteFile(t, "tls.crt", "half a certificate")
	if got := servedName(t, node); got != "cadastre.test" {
		t.Fatalf("serving the certificate of %q while the file is damaged", got)
	}
	if err := os.Remove(config.Path("tls.key")); err != nil {
		t.Fatal(err)
	}
	if got := servedName(t, node); got != "cadastre.test" {
		t.Fatalf("serving the certificate of %q while the key is missing", got)
	}
	config.WriteCertificate(t, "renewed.test")
	if got := servedName(t, node); got != "renewed.test" {
		t.Fatalf("serving the certificate of %q once the files are good again", got)
	}
}

func servedName(t *testing.T, node *harness.Node) string {
	t.Helper()
	connection, err := tls.Dial("tcp", node.Address, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	return connection.ConnectionState().PeerCertificates[0].Subject.CommonName
}
