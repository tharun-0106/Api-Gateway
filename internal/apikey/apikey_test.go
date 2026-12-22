package apikey

import (
	"crypto/sha256"
	"strings"
	"testing"
)

func TestGenerateMakesDistinctWellFormedKeys(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		key, hash := Generate()
		if !WellFormed(key) {
			t.Fatalf("generated key %q is not well formed", key)
		}
		if len(key) != len(Prefix)+43 {
			t.Fatalf("key length %d, want %d", len(key), len(Prefix)+43)
		}
		if hash != sha256.Sum256([]byte(key)) {
			t.Fatal("returned hash is not the SHA-256 of the key")
		}
		if seen[key] {
			t.Fatal("the same key was generated twice")
		}
		seen[key] = true
	}
}

func TestOfIsStable(t *testing.T) {
	key, hash := Generate()
	first, second := Of(key), Of(key)
	if first != hash || second != hash {
		t.Fatal("hashing the same key gave different results")
	}
	other, _ := Generate()
	if Of(other) == hash {
		t.Fatal("two keys have the same hash")
	}
}

func TestWellFormedRejects(t *testing.T) {
	good, _ := Generate()
	rest := strings.TrimPrefix(good, Prefix)
	for name, key := range map[string]string{
		"empty":          "",
		"no prefix":      rest,
		"wrong prefix":   "sk_" + rest,
		"too short":      good[:len(good)-1],
		"too long":       good + "A",
		"bad character":  Prefix + "+" + rest[1:],
		"padding":        Prefix + rest[:len(rest)-1] + "=",
		"prefix only":    Prefix,
		"surrounding ws": " " + good,
	} {
		if WellFormed(key) {
			t.Errorf("%s: %q accepted", name, key)
		}
	}
}
