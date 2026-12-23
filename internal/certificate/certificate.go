// Package certificate serves a TLS certificate from files and follows changes
// to them.
package certificate

import (
	"crypto/tls"
	"log/slog"
	"os"
	"sync"
)

// Source is a certificate and key on disk, read again when either file changes.
type Source struct {
	certificateFile, keyFile string
	log                      *slog.Logger

	mu              sync.Mutex
	current         *tls.Certificate
	certificateSeen os.FileInfo
	keySeen         os.FileInfo
}

func Open(certificateFile, keyFile string, log *slog.Logger) (*Source, error) {
	s := &Source{certificateFile: certificateFile, keyFile: keyFile, log: log}
	if _, err := s.refresh(); err != nil {
		return nil, err
	}
	return s, nil
}

// Get returns the certificate for a new connection. A replacement that cannot
// be used is logged once, and the last good certificate stays in use.
func (s *Source) Get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed, err := s.refresh()
	switch {
	case err != nil:
		s.log.Error("keeping the previous API certificate", "error", err)
	case changed:
		s.log.Info("API certificate replaced", "file", s.certificateFile)
	}
	return s.current, nil
}

func (s *Source) refresh() (changed bool, err error) {
	certificateNow, certificateErr := os.Stat(s.certificateFile)
	keyNow, keyErr := os.Stat(s.keyFile)
	if s.current != nil && unchanged(s.certificateSeen, certificateNow) && unchanged(s.keySeen, keyNow) {
		return false, nil
	}
	s.certificateSeen, s.keySeen = certificateNow, keyNow
	if certificateErr != nil {
		return false, certificateErr
	}
	if keyErr != nil {
		return false, keyErr
	}
	pair, err := tls.LoadX509KeyPair(s.certificateFile, s.keyFile)
	if err != nil {
		return false, err
	}
	s.current = &pair
	return true, nil
}

func unchanged(before, now os.FileInfo) bool {
	if before == nil || now == nil {
		return before == nil && now == nil
	}
	return os.SameFile(before, now) && before.ModTime().Equal(now.ModTime()) && before.Size() == now.Size()
}
