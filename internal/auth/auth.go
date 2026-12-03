// Package auth handles Bellwether API keys.
//
// A key looks like "bw_live_<40 hex chars>". It is shown exactly once, when it
// is generated. Only its SHA-256 hash is ever configured or stored, so a leaked
// config file or database does not leak usable keys. Keys carry 160 bits of
// randomness, so an unsalted fast hash is appropriate (there is nothing to
// brute-force, unlike a human password).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Prefix marks a Bellwether key so it is easy to spot in logs and secret scanners.
const Prefix = "bw_live_"

// Generate creates a new key and returns it with its hash.
func Generate() (key, hash string, err error) {
	var b [20]byte
	if _, err = rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("generate key: %w", err)
	}
	key = Prefix + hex.EncodeToString(b[:])
	return key, Hash(key), nil
}

// Hash returns the hex SHA-256 of a key.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Store maps key hashes to the name of the project that owns the key.
type Store struct {
	byHash map[string]string
}

// NewStore builds a store from a hash -> name map.
func NewStore(byHash map[string]string) *Store {
	cp := make(map[string]string, len(byHash))
	for h, n := range byHash {
		cp[h] = n
	}
	return &Store{byHash: cp}
}

// Len reports how many keys are configured.
func (s *Store) Len() int { return len(s.byHash) }

// Authenticate returns the project name for a presented key.
func (s *Store) Authenticate(key string) (name string, ok bool) {
	if !strings.HasPrefix(key, Prefix) || len(key) > 128 {
		return "", false
	}
	name, ok = s.byHash[Hash(key)]
	return name, ok
}

// ParseKeys parses "name:sha256hex,name2:sha256hex" into a hash -> name map.
func ParseKeys(spec string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, hash, found := strings.Cut(part, ":")
		name, hash = strings.TrimSpace(name), strings.ToLower(strings.TrimSpace(hash))
		if !found || name == "" {
			return nil, errors.New("key entries must look like name:sha256hex")
		}
		if len(hash) != 64 {
			return nil, fmt.Errorf("key %q: hash must be 64 hex characters", name)
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return nil, fmt.Errorf("key %q: hash is not valid hex", name)
		}
		out[hash] = name
	}
	return out, nil
}
