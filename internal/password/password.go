// Package password hashes and checks the emergency admin's password.
package password

import (
	"errors"
	"fmt"
	"regexp"

	"golang.org/x/crypto/bcrypt"
)

const (
	cost    = 12
	minCost = 10
	// maxLength is where bcrypt stops reading a password.
	maxLength = 72
)

var bcryptHash = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)

func Hash(password []byte) (string, error) {
	if len(password) == 0 {
		return "", errors.New("the password is empty")
	}
	if len(password) > maxLength {
		return "", fmt.Errorf("the password is longer than %d bytes", maxLength)
	}
	hash, err := bcrypt.GenerateFromPassword(password, cost)
	return string(hash), err
}

// CheckHash reports whether hash is usable. Its error never quotes the hash,
// which may be a password put there by mistake; bcrypt's own errors do. Nor
// does bcrypt notice a truncated hash.
func CheckHash(hash string) error {
	found, err := bcrypt.Cost([]byte(hash))
	if err != nil || !bcryptHash.MatchString(hash) {
		return errors.New("not a bcrypt hash; make one with `cadastre hash-password`")
	}
	if found < minCost {
		return fmt.Errorf("the bcrypt cost is %d, and must be at least %d", found, minCost)
	}
	return nil
}

func Matches(hash string, password []byte) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), password) == nil
}
