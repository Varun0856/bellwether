package main

import "testing"

func TestLocalAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0:9090":   "127.0.0.1:9090",
		":8080":          "127.0.0.1:8080",
		"[::]:9090":      "127.0.0.1:9090",
		"127.0.0.1:9091": "127.0.0.1:9091",
		"10.1.2.3:9090":  "10.1.2.3:9090",
		"localhost:8080": "localhost:8080",
		"not-an-address": "not-an-address",
	} {
		if got := localAddr(in); got != want {
			t.Errorf("localAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSetDefaultKeepsOperatorValues(t *testing.T) {
	t.Setenv("BELLWETHER_TEST_A", "mine")
	setDefault("BELLWETHER_TEST_A", "default")
	if got := envOr("BELLWETHER_TEST_A", "x"); got != "mine" {
		t.Fatalf("operator value overwritten: %q", got)
	}
	t.Setenv("BELLWETHER_TEST_B", "")
	setDefault("BELLWETHER_TEST_B", "default")
	if got := envOr("BELLWETHER_TEST_B", "x"); got != "default" {
		t.Fatalf("default not applied: %q", got)
	}
}
