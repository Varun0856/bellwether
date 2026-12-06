package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

// Reloader keeps a Store in step with a keys file, so a key can be added or
// revoked by editing the file, with no restart. The file uses the same format
// as the BELLWETHER_KEYS variable, one name:hash per line, # for comments.
// Keys from the environment (Static) always stay in force.
//
// A file that cannot be read or parsed never replaces working keys: a typo
// must not lock every agent out. An empty file is refused for the same reason
// (editors briefly leave a file empty while saving). To revoke every file key,
// replace them with a key nobody has.
type Reloader struct {
	Store  *Store
	Static map[string]string // from the environment; merged with the file
	Path   string
	Log    *slog.Logger
	Every  time.Duration // how often to look for changes (default 5s)

	last     [32]byte // hash of the file contents last applied
	reloads  atomic.Int64
	failures atomic.Int64
}

// Reloads and Failures count successful changes and refused or failed reloads.
func (r *Reloader) Reloads() int64  { return r.reloads.Load() }
func (r *Reloader) Failures() int64 { return r.failures.Load() }

// merged reads the file and combines it with the static keys.
func (r *Reloader) merged() (map[string]string, [32]byte, error) {
	raw, err := os.ReadFile(r.Path)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("read keys file: %w", err)
	}
	fileKeys, err := ParseKeys(string(raw))
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("keys file: %w", err)
	}
	if len(fileKeys) == 0 {
		return nil, [32]byte{}, errors.New("keys file has no keys")
	}
	out := make(map[string]string, len(r.Static)+len(fileKeys))
	for h, n := range r.Static {
		out[h] = n
	}
	for h, n := range fileKeys {
		out[h] = n
	}
	return out, sha256.Sum256(raw), nil
}

// Load applies the file once at startup. Unlike later reloads it returns the
// error, so a bad file stops the gateway from starting.
func (r *Reloader) Load() error {
	keys, sum, err := r.merged()
	if err != nil {
		return err
	}
	r.Store.Replace(keys)
	r.last = sum
	return nil
}

// Reload applies the file if it changed. It reports whether keys were replaced.
func (r *Reloader) Reload() (bool, error) {
	keys, sum, err := r.merged()
	if err != nil {
		r.failures.Add(1)
		return false, err
	}
	if sum == r.last {
		return false, nil
	}
	before := r.Store.Len()
	r.Store.Replace(keys)
	r.last = sum
	r.reloads.Add(1)
	if r.Log != nil {
		r.Log.Info("keys reloaded", "path", r.Path, "keys", len(keys), "previous", before)
	}
	return true, nil
}

// Run checks for changes every Every until ctx ends, and immediately whenever
// something arrives on nudge (for example on SIGHUP). Failures are logged and
// the previous keys stay in force. Run must be the only caller of Reload after
// startup.
func (r *Reloader) Run(ctx context.Context, nudge <-chan struct{}) {
	every := r.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	lastErr := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-nudge:
		}
		_, err := r.Reload()
		switch {
		case err == nil:
			lastErr = ""
		case err.Error() != lastErr: // a file that stays broken is logged once, not every poll
			lastErr = err.Error()
			if r.Log != nil {
				r.Log.Warn("keys not reloaded: keeping the previous keys", "path", r.Path, "error", lastErr)
			}
		}
	}
}
