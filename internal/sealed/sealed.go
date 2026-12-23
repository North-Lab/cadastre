// Package sealed encrypts the secrets in the replicated state with the key that
// the operator supplies.
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
)

// ErrWrongKey means that another key encrypted the secret, or that it is damaged.
var ErrWrongKey = errors.New("this encryption key does not decrypt it")

// Box encrypts and decrypts with one key.
type Box struct{ aead cipher.AEAD }

// NewBox takes a key of 32 random bytes.
func NewBox(key []byte) (*Box, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead}, nil
}

// Seal encrypts a secret. The purpose is not secret, and Open needs the same
// one, so that a secret cannot be moved to where it would mean something else.
// Sealing the same secret again gives another text.
func (b *Box) Seal(purpose string, secret []byte) string {
	return base64.StdEncoding.EncodeToString(b.aead.Seal(nil, nil, secret, []byte(purpose)))
}

func (b *Box) Open(purpose, text string) ([]byte, error) {
	encrypted, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, ErrWrongKey
	}
	secret, err := b.aead.Open(nil, nil, encrypted, []byte(purpose))
	if err != nil {
		return nil, ErrWrongKey
	}
	return secret, nil
}
