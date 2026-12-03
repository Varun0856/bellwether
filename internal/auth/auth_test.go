package auth

import (
	"strings"
	"testing"
)

func TestGenerateAndAuthenticate(t *testing.T) {
	key, hash, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, Prefix) || len(hash) != 64 {
		t.Fatalf("bad key/hash: %q %q", key, hash)
	}
	keys, err := ParseKeys("proj:" + hash)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(keys)
	if name, ok := s.Authenticate(key); !ok || name != "proj" {
		t.Fatalf("valid key rejected: %q %v", name, ok)
	}
	for _, bad := range []string{"", "bw_live_nope", hash, key + "x", strings.Repeat("a", 500)} {
		if _, ok := s.Authenticate(bad); ok {
			t.Errorf("key %q must be rejected", bad)
		}
	}
}

func TestKeysAreUnique(t *testing.T) {
	a, _, _ := Generate()
	b, _, _ := Generate()
	if a == b {
		t.Fatal("keys must be unique")
	}
}

func TestParseKeysErrors(t *testing.T) {
	for _, in := range []string{"nocolon", ":abc", "p:short", "p:" + strings.Repeat("z", 64)} {
		if _, err := ParseKeys(in); err == nil {
			t.Errorf("ParseKeys(%q) should fail", in)
		}
	}
	if m, err := ParseKeys(""); err != nil || len(m) != 0 {
		t.Errorf("empty spec should yield no keys, got %v %v", m, err)
	}
}
