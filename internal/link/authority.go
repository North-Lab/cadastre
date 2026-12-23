// Package link connects the nodes of a cluster to each other over TLS, with
// certificates from the cluster's own authority.
package link

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/North-Lab/cadastre/internal/nodes"
)

const (
	// A certificate starts in the past and is renewed long before its end, so
	// that nodes whose clocks differ by weeks still accept each other's.
	backdated    = 30 * 24 * time.Hour
	lifetime     = 60 * 24 * time.Hour
	renewBefore  = 30 * 24 * time.Hour
	organization = "Cadastre cluster"
)

// The authority cannot be replaced, so no clock may have a say in how long it lasts.
// The second is what RFC 5280, section 4.1.2.5, gives for a certificate without an end.
var (
	authorityStart = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	authorityEnd   = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
)

// Identity is who a certificate is for.
type Identity struct {
	ID     string
	Number uint64
}

// Authority signs the certificates of the nodes.
type Authority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

// NewAuthority returns a new certificate in DER and its key in PKCS #8.
func NewAuthority() (certificate, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{organization}, CommonName: rand.Text()},
		NotBefore:             authorityStart,
		NotAfter:              authorityEnd,
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
	}
	certificate, err = x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return nil, nil, err
	}
	key, err = x509.MarshalPKCS8PrivateKey(private)
	return certificate, key, err
}

func ReadAuthority(certificate, key []byte) (Authority, error) {
	parsed, err := x509.ParseCertificate(certificate)
	if err != nil {
		return Authority{}, err
	}
	private, err := x509.ParsePKCS8PrivateKey(key)
	if err != nil {
		return Authority{}, err
	}
	signer, ok := private.(*ecdsa.PrivateKey)
	if !ok || !signer.PublicKey.Equal(parsed.PublicKey) {
		return Authority{}, errors.New("the key of the certificate authority does not fit its certificate")
	}
	return Authority{parsed, signer}, nil
}

func (a Authority) Fingerprint() string { return nodes.Fingerprint(a.certificate.Raw) }

// issue signs a certificate for a node. The chain has the authority too, for a
// node that wants to join and knows only its fingerprint.
func (a Authority) issue(to Identity, now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{Organization: []string{organization}, CommonName: to.ID, SerialNumber: strconv.FormatUint(to.Number, 10)},
		NotBefore:    now.Add(-backdated),
		NotAfter:     now.Add(lifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(certificate)
	return &tls.Certificate{Certificate: [][]byte{certificate, a.certificate.Raw}, PrivateKey: key, Leaf: leaf}, err
}

func verify(leaf, authority *x509.Certificate, now time.Time) (Identity, error) {
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	options := x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	if _, err := leaf.Verify(options); err != nil {
		return Identity{}, err
	}
	number, err := strconv.ParseUint(leaf.Subject.SerialNumber, 10, 64)
	if err != nil || leaf.IsCA {
		return Identity{}, errors.New("the certificate is not that of a node")
	}
	return Identity{leaf.Subject.CommonName, number}, nil
}

// Roster says who belongs to the cluster, as one node knows it.
type Roster struct {
	Authority Authority
	Self      Identity
	Nodes     map[Identity]bool
	// Revision is the highest number that this roster knows of.
	Revision uint64
}

// Has trusts a node with a higher number than any in the roster. It joined after
// this node last heard of a change, and may be the leader that will tell of it.
func (r *Roster) Has(node Identity) bool { return r.Nodes[node] || node.Number > r.Revision }

func (r *Roster) check(node Identity) error {
	if !r.Has(node) {
		return fmt.Errorf("the node %q does not belong to the cluster any more", node.ID)
	}
	return nil
}
