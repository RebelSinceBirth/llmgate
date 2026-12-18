package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// KeyEntry is one client key as stored on disk: a name for the logs and the
// SHA-256 of the key. The key itself is never stored.
type KeyEntry struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// KeyStore checks presented keys against the stored hashes.
type KeyStore struct {
	names  []string
	hashes [][]byte
}

// LoadKeys reads a JSON array of KeyEntry from path.
func LoadKeys(path string) (*KeyStore, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []KeyEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return NewKeyStore(entries)
}

// NewKeyStore validates entries and builds a store.
func NewKeyStore(entries []KeyEntry) (*KeyStore, error) {
	if len(entries) == 0 {
		return nil, errors.New("no keys configured")
	}
	ks := &KeyStore{}
	seen := map[string]bool{}
	for i, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			return nil, fmt.Errorf("key %d: missing name", i)
		}
		if seen[name] {
			return nil, fmt.Errorf("key %d: duplicate name %q", i, name)
		}
		h, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(e.SHA256)))
		if err != nil || len(h) != sha256.Size {
			return nil, fmt.Errorf("key %q: sha256 must be 64 hex characters", name)
		}
		seen[name] = true
		ks.names = append(ks.names, name)
		ks.hashes = append(ks.hashes, h)
	}
	return ks, nil
}

// Len reports how many keys are loaded.
func (k *KeyStore) Len() int { return len(k.names) }

// Lookup returns the name of the key matching token, or "" if none match.
// Every stored hash is compared in constant time, so response timing does
// not reveal how close a guess was or which entry matched.
func (k *KeyStore) Lookup(token string) string {
	sum := sha256.Sum256([]byte(token))
	match := ""
	for i, h := range k.hashes {
		if subtle.ConstantTimeCompare(sum[:], h) == 1 {
			match = k.names[i]
		}
	}
	return match
}
