// Package apikey makes customer API keys and the hashes they are stored as.
//
// A key is "gwk_" followed by 32 random bytes in unpadded base64url. Only its
// SHA-256 hash is stored. A plain hash is enough here, unlike for passwords:
// a key has 256 random bits, so there is nothing to guess and a slow hash
// would only add latency to every request.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// Prefix marks a string as one of this gateway's keys, which helps secret
// scanners and people recognise a leaked key.
const Prefix = "gwk_"

const randomBytes = 32

var encodedLen = base64.RawURLEncoding.EncodedLen(randomBytes)

// Hash is the SHA-256 of a key: what is stored, cached and looked up.
type Hash [sha256.Size]byte

// Generate returns a new key and its hash. The key must be shown to the
// customer once and then forgotten.
func Generate() (string, Hash) {
	b := make([]byte, randomBytes)
	_, _ = rand.Read(b) // never fails: crypto/rand aborts the program instead
	key := Prefix + base64.RawURLEncoding.EncodeToString(b)
	return key, Of(key)
}

// Of returns the hash of key.
func Of(key string) Hash { return sha256.Sum256([]byte(key)) }

// WellFormed reports whether key has the shape of a generated key. Anything
// else can be rejected without a database lookup.
func WellFormed(key string) bool {
	rest, ok := strings.CutPrefix(key, Prefix)
	if !ok || len(rest) != encodedLen {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(rest)
	return err == nil
}
