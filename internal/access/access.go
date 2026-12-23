// Package access holds what API tokens and people's sessions share: the role
// they carry, and the hash that is kept in place of their secret.
package access

import (
	"crypto/sha256"
	"encoding/hex"
)

type Role string

const (
	Admin    Role = "admin"
	ReadOnly Role = "read-only"
)

// Hash needs no salt and no slow function, because nobody can guess the random
// values that it is for.
func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
