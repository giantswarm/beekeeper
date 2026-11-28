package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// keySize is the number of random bytes in a runner key.
const keySize = 32

// NewRunnerKey returns a new runner key, 32 random bytes in unpadded
// base64url, and its hash. Only the hash is stored.
func NewRunnerKey() (key, hash string, err error) {
	b := make([]byte, keySize)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	key = base64.RawURLEncoding.EncodeToString(b)
	return key, HashRunnerKey(key), nil
}

// HashRunnerKey is the SHA-256 of a runner key in hex, as `spec.keyHash`
// holds it.
func HashRunnerKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// IsJWT reports whether a bearer credential has a JWT's shape rather than a
// runner key's: a runner key has no dots.
func IsJWT(bearer string) bool { return strings.Count(bearer, ".") == 2 }
