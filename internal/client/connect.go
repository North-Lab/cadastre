package client

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"
)

// The environment variables that the command line and the OpenTofu provider share.
const (
	URLVariable         = "CADASTRE_URL"
	CertificateVariable = "CADASTRE_CA_CERTIFICATE_FILE"
)

const requestTimeout = time.Minute

// CheckAddress refuses an address that is not HTTPS, because credentials go
// with the requests.
func CheckAddress(address string) error {
	parsed, err := url.Parse(address)
	if err == nil && parsed.User != nil {
		return errors.New("it must not have a user name or password")
	}
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return errors.New("it must be an address such as https://192.0.2.1:8443")
	}
	return nil
}

// HTTPClient returns a client for a node that uses a certificate from one
// of these roots, or from the system's if they are nil.
func HTTPClient(roots *x509.CertPool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	return &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		// Go would send the credentials along, even to http on the same host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// TrustedRoots returns nil, which means the system's certificates, without a file.
func TrustedRoots(file string) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s has no PEM certificate", file)
	}
	return roots, nil
}
