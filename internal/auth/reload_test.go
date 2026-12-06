package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeKeys(t *testing.T, path string, lines ...string) {
	t.Helper()
	body := ""
	for _, l := range lines {
		body += l + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newReloader(t *testing.T, static map[string]string, lines ...string) (*Reloader, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys")
	writeKeys(t, path, lines...)
	rl := &Reloader{Store: NewStore(static), Static: static, Path: path}
	if err := rl.Load(); err != nil {
		t.Fatal(err)
	}
	return rl, path
}

func TestReloadAddsAndRevokesKeysWithoutTouchingEnvKeys(t *testing.T) {
	envKey, envHash, _ := Generate()
	k1, h1, _ := Generate()
	k2, h2, _ := Generate()
	rl, path := newReloader(t, map[string]string{envHash: "fromenv"}, "alpha:"+h1)

	if _, ok := rl.Store.Authenticate(k1); !ok {
		t.Fatal("file key must work after Load")
	}
	if changed, err := rl.Reload(); changed || err != nil {
		t.Fatalf("an unchanged file must do nothing: %v %v", changed, err)
	}

	writeKeys(t, path, "beta:"+h2) // alpha revoked, beta added
	changed, err := rl.Reload()
	if !changed || err != nil {
		t.Fatalf("changed file must apply: %v %v", changed, err)
	}
	if _, ok := rl.Store.Authenticate(k1); ok {
		t.Error("a key removed from the file must stop working")
	}
	if name, ok := rl.Store.Authenticate(k2); !ok || name != "beta" {
		t.Error("a key added to the file must start working")
	}
	if name, ok := rl.Store.Authenticate(envKey); !ok || name != "fromenv" {
		t.Error("keys from the environment must survive every reload")
	}
	if rl.Reloads() != 1 {
		t.Errorf("reloads = %d", rl.Reloads())
	}
}

func TestBadOrEmptyFileKeepsWorkingKeys(t *testing.T) {
	k, h, _ := Generate()
	rl, path := newReloader(t, nil, "alpha:"+h)

	for name, body := range map[string]string{
		"typo":    "alpha:not-hex",
		"empty":   "",
		"comment": "# everything removed\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if changed, err := rl.Reload(); changed || err == nil {
			t.Errorf("%s: must be refused, got changed=%v err=%v", name, changed, err)
		}
		if _, ok := rl.Store.Authenticate(k); !ok {
			t.Fatalf("%s: a refused reload must keep the old keys", name)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := rl.Reload(); err == nil {
		t.Error("a missing file must be an error")
	}
	if _, ok := rl.Store.Authenticate(k); !ok {
		t.Fatal("a missing file must keep the old keys")
	}
	if rl.Failures() != 4 {
		t.Errorf("failures = %d, want 4", rl.Failures())
	}
}

func TestLoadFailsOnBadFileSoStartupStops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	writeKeys(t, path, "alpha:zzz")
	rl := &Reloader{Store: NewStore(nil), Path: path}
	if err := rl.Load(); err == nil {
		t.Fatal("a bad file at startup must be an error")
	}
	if err := (&Reloader{Store: NewStore(nil), Path: path + ".missing"}).Load(); err == nil {
		t.Fatal("a missing file at startup must be an error")
	}
}

func TestRunNoticesChangesAndNudges(t *testing.T) {
	k2, h2, _ := Generate()
	_, h1, _ := Generate()
	rl, path := newReloader(t, nil, "alpha:"+h1)
	rl.Every = time.Hour // only the nudge can trigger a reload in this test
	nudge := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rl.Run(ctx, nudge); close(done) }()

	writeKeys(t, path, "beta:"+h2)
	nudge <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := rl.Store.Authenticate(k2); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := rl.Store.Authenticate(k2); !ok {
		t.Fatal("a nudge must reload the file")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
