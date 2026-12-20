// Package selftest answers one question with one command: does this build of
// Bellwether actually work? It starts the real binary as a child process, with
// a fake model provider, and drives it the way real agents, operators and
// attackers would, printing a checklist.
//
// It tests the program as deployed (real flags, real wiring, real ports), not
// pieces of it, so it catches what unit tests cannot: a setting that is read
// but never applied, a route that was never registered, a shutdown that drops
// calls. It needs no Docker, no database and no money.
package selftest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/demo"
)

// Options configures a run.
type Options struct {
	// Exe is the bellwether binary to test.
	Exe string
	// Out receives the checklist.
	Out io.Writer
	// DatabaseURL, when set, also checks that incidents are stored and served.
	// The test writes rows for projects named st-main-XXXXXX and
	// st-budget-XXXXXX (a fresh suffix every run, so spend left in the
	// database by an earlier run never changes the result), so give it
	// a test database, not one with data you care about.
	DatabaseURL string
}

type check struct {
	name  string
	needs string // non-empty: skipped unless Options.DatabaseURL is set
	run   func(*world) error
}

// Run runs every check and returns how many failed. It starts the gateway
// twice: once in normal (enforce) mode, and once in observe mode.
func Run(ctx context.Context, opt Options) int {
	out := opt.Out
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprintf(out, "Bellwether selftest: real binary %s, fake provider, no money spent\n", opt.Exe)

	passed, failed, skipped := 0, 0, 0
	suite := func(title string, extraEnv []string, checks func(*world) []check) {
		fmt.Fprintf(out, "\n%s\n", title)
		w, err := start(ctx, opt, extraEnv)
		if err != nil {
			fmt.Fprintf(out, "  ✗ could not start the gateway: %v\n", err)
			failed++
			return
		}
		defer w.stop()
		for _, c := range checks(w) {
			if c.needs != "" && opt.DatabaseURL == "" {
				fmt.Fprintf(out, "  - %-62s skipped (%s)\n", c.name, c.needs)
				skipped++
				continue
			}
			t0 := time.Now()
			err := safely(func() error { return c.run(w) })
			el := time.Since(t0).Round(10 * time.Millisecond)
			if err != nil {
				fmt.Fprintf(out, "  ✗ %-62s %s\n      %v\n", c.name, el, err)
				failed++
				continue
			}
			fmt.Fprintf(out, "  ✓ %-62s %s\n", c.name, el)
			passed++
		}
		if failed > 0 {
			fmt.Fprintf(out, "\nLast lines from the gateway log:\n%s\n", w.logTail(15))
		}
	}
	suite("Enforce mode (the default)", nil, (*world).checks)
	suite("Observe mode (alerts, never blocks)", []string{"BELLWETHER_MODE=observe"}, (*world).observeChecks)

	fmt.Fprintf(out, "\n%d passed, %d failed, %d skipped\n", passed, failed, skipped)
	return failed
}

func safely(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("check crashed: %v", r)
		}
	}()
	return f()
}

// ---------------------------------------------------------------- environment

type world struct {
	gw, admin, api string

	keyMain, keyBudget   string // gateway keys from the environment
	projMain, projBudget string // project names, unique to this run
	keyFileA, keyFileB   string // gateway keys that live in the reloadable file
	readAll              string // read-only key that sees every project
	keysFile             string

	provider *fakeProvider
	srv      *http.Server
	hook     *hookReceiver
	dbURL    string
	hookSrv  *http.Server
	cmd      *exec.Cmd
	exited   chan error
	logBuf   *syncBuffer
	dir      string
	client   *http.Client
	seq      int
	mu       sync.Mutex
}

func (w *world) next() int { w.mu.Lock(); defer w.mu.Unlock(); w.seq++; return w.seq }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func (w *world) logTail(n int) string {
	lines := strings.Split(strings.TrimSpace(w.logBuf.String()), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// fakeProvider is demo.Provider plus a window for the test: it can be told how
// long to take, and it remembers what headers each call arrived with.
type fakeProvider struct {
	mu   sync.Mutex
	seen map[string]http.Header
}

func (p *fakeProvider) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if tag := r.Header.Get("X-Selftest-Tag"); tag != "" {
		p.mu.Lock()
		p.seen[tag] = r.Header.Clone()
		p.mu.Unlock()
	}
	d := time.Millisecond
	if v, err := strconv.Atoi(r.Header.Get("X-Selftest-Delay-Ms")); err == nil && v > 0 {
		d = time.Duration(v) * time.Millisecond
	}
	demo.Provider{Latency: d}.ServeHTTP(rw, r)
}

func (p *fakeProvider) headers(tag string) http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen[tag]
}

// hookReceiver stands in for a customer's alert endpoint. It checks the
// signature of every request, the way a real receiver should.
type hookReceiver struct {
	secret string
	mu     sync.Mutex
	events []map[string]any
	bad    int
}

func (h *hookReceiver) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	mac := hmac.New(sha256.New, []byte(h.secret))
	mac.Write([]byte(r.Header.Get("X-Bellwether-Timestamp") + "."))
	mac.Write(b)
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Header.Get("X-Bellwether-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		h.bad++
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	var ev map[string]any
	if json.Unmarshal(b, &ev) == nil {
		h.events = append(h.events, ev)
	}
}

// count returns how many verified alerts of this reason arrived, and how many
// had a bad signature.
func (h *hookReceiver) count(event, reason string) (n, bad int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.events {
		if e["event"] == event && e["reason"] == reason {
			n++
		}
	}
	return n, h.bad
}

func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

func start(ctx context.Context, opt Options, extraEnv []string) (*world, error) {
	if opt.Exe == "" {
		return nil, errors.New("no binary to test")
	}
	w := &world{
		provider: &fakeProvider{seen: map[string]http.Header{}},
		logBuf:   &syncBuffer{},
		client:   &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}},
		exited:   make(chan error, 1),
	}
	var err error
	if w.dir, err = os.MkdirTemp("", "bellwether-selftest-"); err != nil {
		return nil, err
	}

	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	w.srv = &http.Server{Handler: w.provider, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = w.srv.Serve(pl) }()

	w.dbURL = opt.DatabaseURL
	w.hook = &hookReceiver{secret: "selftest-shared-secret"}
	hl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	w.hookSrv = &http.Server{Handler: w.hook, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = w.hookSrv.Serve(hl) }()

	var addrs [3]string
	for i := range addrs {
		if addrs[i], err = freeAddr(); err != nil {
			return nil, err
		}
	}
	w.gw, w.admin, w.api = "http://"+addrs[0], "http://"+addrs[1], "http://"+addrs[2]

	var hMain, hBudget, hA, hB, hRead string
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	w.projMain = "st-main-" + hex.EncodeToString(suffix[:])
	w.projBudget = "st-budget-" + hex.EncodeToString(suffix[:])
	w.keyMain, hMain, _ = auth.Generate()
	w.keyBudget, hBudget, _ = auth.Generate()
	w.keyFileA, hA, _ = auth.Generate()
	w.keyFileB, hB, _ = auth.Generate()
	w.readAll, hRead, _ = auth.GenerateRead()
	w.keysFile = filepath.Join(w.dir, "keys")
	if err := os.WriteFile(w.keysFile, []byte("file-a:"+hA+"\n"), 0o600); err != nil {
		return nil, err
	}
	_ = hB // written later by the reload check

	provider := "http://" + pl.Addr().String()
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + w.dir,
		"BELLWETHER_KEYS=" + w.projMain + ":" + hMain + "," + w.projBudget + ":" + hBudget,
		"BELLWETHER_KEYS_FILE=" + w.keysFile,
		"BELLWETHER_READ_KEYS=*:" + hRead,
		"BELLWETHER_UPSTREAM_OPENAI=" + provider,
		"BELLWETHER_UPSTREAM_ANTHROPIC=" + provider,
		"BELLWETHER_ALLOW_INSECURE_UPSTREAM=true",
		"BELLWETHER_LISTEN=" + addrs[0],
		"BELLWETHER_ADMIN_LISTEN=" + addrs[1],
		"BELLWETHER_API_LISTEN=" + addrs[2],
		"BELLWETHER_PROJECT_BUDGETS_USD=" + w.projBudget + ":0.05",
		"BELLWETHER_LOOP_THRESHOLD=4",
		"BELLWETHER_LOOP_COOLDOWN=1m",
		"BELLWETHER_MAX_CONCURRENT=2",
		"BELLWETHER_AUTH_FAIL_LIMIT=8",
		"BELLWETHER_EVENTS_LOG=off",
		"BELLWETHER_WEBHOOK_URL=http://" + hl.Addr().String() + "/alerts",
		"BELLWETHER_WEBHOOK_SECRET=" + w.hook.secret,
		"BELLWETHER_DATABASE_URL=" + opt.DatabaseURL,
	}
	env = append(env, extraEnv...) // a later value for the same name wins
	w.cmd = exec.Command(opt.Exe)
	w.cmd.Env = env
	w.cmd.Stdout, w.cmd.Stderr = w.logBuf, w.logBuf
	if err := w.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", opt.Exe, err)
	}
	go func() { w.exited <- w.cmd.Wait() }()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-w.exited:
			w.exited <- err
			return nil, fmt.Errorf("the gateway exited at startup (%v):\n%s", err, w.logTail(10))
		default:
		}
		if resp, err := w.client.Get(w.admin + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return w, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	w.stop()
	return nil, fmt.Errorf("the gateway did not become ready within 30s:\n%s", w.logTail(10))
}

func (w *world) stop() {
	if w.cmd != nil && w.cmd.Process != nil {
		select {
		case <-w.exited: // already gone
		default:
			_ = w.cmd.Process.Kill()
			select {
			case <-w.exited:
			case <-time.After(3 * time.Second):
			}
		}
	}
	if w.srv != nil {
		_ = w.srv.Close()
	}
	if w.hookSrv != nil {
		_ = w.hookSrv.Close()
	}
	_ = os.RemoveAll(w.dir)
}

// ---------------------------------------------------------------- helpers

type reply struct {
	status int
	header http.Header
	body   string
	took   time.Duration
}

// call posts a chat call through the gateway.
func (w *world) call(key, run, model string, stream bool, text string, hdr map[string]string) (reply, error) {
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":%q}]}`, model, stream, text)
	req, _ := http.NewRequest(http.MethodPost, w.gw+"/openai/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Bellwether-Key", key)
	}
	if run != "" {
		req.Header.Set("X-Bellwether-Run-Id", run)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	t0 := time.Now()
	resp, err := w.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, header: resp.Header, body: string(b), took: time.Since(t0)}, nil
}

func (w *world) get(url string, hdr map[string]string) (reply, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, header: resp.Header, body: string(b)}, nil
}

// metric reads one line of /metrics, such as `bellwether_blocked_total{reason="loop_detected"}`.
func (w *world) metric(series string) (float64, error) {
	r, err := w.get(w.admin+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(r.body, "\n") {
		if strings.HasPrefix(line, series+" ") {
			return strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, series+" ")), 64)
		}
	}
	return 0, nil
}

func expect(r reply, err error, want int) error {
	if err != nil {
		return err
	}
	if r.status != want {
		return fmt.Errorf("got HTTP %d, want %d: %s", r.status, want, strings.TrimSpace(r.body))
	}
	return nil
}

// expectN is expect with the wanted status first, so a call can be passed
// straight in: expectN(200)(w.call(...)).
func expectN(want int) func(reply, error) error {
	return func(r reply, err error) error { return expect(r, err, want) }
}

// eventually retries f until it succeeds or the time runs out.
func eventually(d time.Duration, f func() error) error {
	deadline := time.Now().Add(d)
	var err error
	for {
		if err = f(); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// ---------------------------------------------------------------- the checks

func (w *world) checks() []check {
	return []check{
		{name: "starts and reports healthy and ready", run: func(w *world) error {
			for _, p := range []string{"/healthz", "/readyz"} {
				if err := expectN(200)(w.get(w.admin+p, nil)); err != nil {
					return fmt.Errorf("%s: %w", p, err)
				}
			}
			return nil
		}},
		{name: "rejects a missing key and a wrong key", run: func(w *world) error {
			if err := expectN(401)(w.call("", "", "gpt-4o-mini", false, "hi", nil)); err != nil {
				return fmt.Errorf("no key: %w", err)
			}
			return expectN(401)(w.call("bw_live_"+strings.Repeat("0", 40), "", "gpt-4o-mini", false, "hi", nil))
		}},
		{name: "passes a call through; provider key forwarded, Bellwether key not", run: func(w *world) error {
			tag := fmt.Sprintf("pass-%d", w.next())
			r, err := w.call(w.keyMain, "run-pass", "gpt-4o-mini", false, "hello", map[string]string{
				"Authorization": "Bearer sk-selftest-provider-key", "X-Selftest-Tag": tag})
			if err := expect(r, err, 200); err != nil {
				return err
			}
			if !strings.Contains(r.body, "usage") {
				return fmt.Errorf("the provider's answer did not come back: %s", r.body)
			}
			h := w.provider.headers(tag)
			if h == nil {
				return errors.New("the provider never saw the call")
			}
			if h.Get("Authorization") != "Bearer sk-selftest-provider-key" {
				return fmt.Errorf("provider key not forwarded: %q", h.Get("Authorization"))
			}
			if h.Get("X-Bellwether-Key") != "" || h.Get("X-Bellwether-Run-Id") != "" {
				return errors.New("a Bellwether header leaked to the provider")
			}
			return nil
		}},
		{name: "streams: first bytes arrive well before the reply ends", run: func(w *world) error {
			req, _ := http.NewRequest(http.MethodPost, w.gw+"/openai/v1/chat/completions",
				strings.NewReader(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"stream me"}]}`))
			req.Header.Set("X-Bellwether-Key", w.keyMain)
			req.Header.Set("X-Bellwether-Run-Id", "run-stream")
			req.Header.Set("X-Selftest-Delay-Ms", "800")
			t0 := time.Now()
			resp, err := w.client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			buf := make([]byte, 1)
			if _, err := io.ReadFull(resp.Body, buf); err != nil {
				return err
			}
			first := time.Since(t0)
			_, _ = io.Copy(io.Discard, resp.Body)
			total := time.Since(t0)
			if resp.StatusCode != 200 || first > total/2 {
				return fmt.Errorf("status %d, first byte after %s of %s: the stream is being buffered", resp.StatusCode, first.Round(time.Millisecond), total.Round(time.Millisecond))
			}
			return nil
		}},
		{name: "blocks a looping run with 429 and a Retry-After, and raises one incident", run: func(w *world) error {
			var last reply
			for i := 1; i <= 8; i++ {
				r, err := w.call(w.keyMain, "run-loop", "gpt-4o-mini", false, "the very same question", nil)
				if err != nil {
					return err
				}
				last = r
				if r.status == 429 {
					break
				}
			}
			if last.status != 429 || last.header.Get("Retry-After") == "" || !strings.Contains(last.body, "bellwether_loop_detected") {
				return fmt.Errorf("never blocked (last: %d %s)", last.status, last.body)
			}
			// a different run of the same project must be unaffected
			if err := expectN(200)(w.call(w.keyMain, "run-other", "gpt-4o-mini", false, "the very same question", nil)); err != nil {
				return fmt.Errorf("an unrelated run was blocked too: %w", err)
			}
			return eventually(3*time.Second, func() error {
				n, err := w.metric(`bellwether_incidents_total{reason="loop_detected"}`)
				if err != nil || n != 1 {
					return fmt.Errorf("loop incidents = %v (want exactly 1), err %v", n, err)
				}
				return nil
			})
		}},
		{name: "stops a project at its daily budget and raises one incident", run: func(w *world) error {
			var last reply
			for i := 1; i <= 40; i++ {
				r, err := w.call(w.keyBudget, "", "claude-opus-4", false, fmt.Sprintf("expensive question %d", i), nil)
				if err != nil {
					return err
				}
				last = r
				if r.status == 429 {
					break
				}
			}
			if last.status != 429 || !strings.Contains(last.body, "bellwether_budget_exceeded") || last.header.Get("Retry-After") == "" {
				return fmt.Errorf("never blocked (last: %d %s)", last.status, last.body)
			}
			// other projects keep working
			if err := expectN(200)(w.call(w.keyMain, "run-after-budget", "gpt-4o-mini", false, "unrelated", nil)); err != nil {
				return fmt.Errorf("another project was blocked too: %w", err)
			}
			return eventually(3*time.Second, func() error {
				n, err := w.metric(`bellwether_incidents_total{reason="budget_exceeded"}`)
				if err != nil || n != 1 {
					return fmt.Errorf("budget incidents = %v (want exactly 1), err %v", n, err)
				}
				return nil
			})
		}},
		{name: "sends one signed webhook alert per incident", run: func(w *world) error {
			return eventually(8*time.Second, func() error {
				loops, bad := w.hook.count("incident", "loop_detected")
				budgets, _ := w.hook.count("incident", "budget_exceeded")
				if bad > 0 {
					return fmt.Errorf("%d alert(s) arrived with a bad signature", bad)
				}
				if loops != 1 || budgets != 1 {
					return fmt.Errorf("alerts received: loop=%d budget=%d (want 1 each)", loops, budgets)
				}
				return nil
			})
		}},
		{name: "status reports mode and degraded state (no database here, so degraded)", run: func(w *world) error {
			r, err := w.get(w.api+"/v1/status", map[string]string{"X-Bellwether-Key": w.readAll})
			if err := expectN(200)(r, err); err != nil {
				return err
			}
			var s struct {
				Mode     string   `json:"mode"`
				Degraded bool     `json:"degraded"`
				Reasons  []string `json:"degraded_reasons"`
			}
			if err := json.Unmarshal([]byte(r.body), &s); err != nil {
				return err
			}
			wantDegraded := w.dbURL == ""
			if s.Mode != "enforce" && s.Mode != "observe" || s.Degraded != wantDegraded {
				return fmt.Errorf("mode=%q degraded=%v reasons=%v, want degraded=%v", s.Mode, s.Degraded, s.Reasons, wantDegraded)
			}
			return nil
		}},
		{name: "caps calls in flight per project (limit 2 here)", run: func(w *world) error {
			var wg sync.WaitGroup
			codes := make([]int, 6)
			for i := range codes {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					r, err := w.call(w.keyMain, fmt.Sprintf("run-conc-%d", i), "gpt-4o-mini", false, fmt.Sprintf("slow %d", i),
						map[string]string{"X-Selftest-Delay-Ms": "700"})
					if err == nil {
						codes[i] = r.status
					}
				}(i)
			}
			wg.Wait()
			ok, limited := 0, 0
			for _, c := range codes {
				switch c {
				case 200:
					ok++
				case 429:
					limited++
				}
			}
			if ok < 2 || limited < 1 || ok+limited != len(codes) {
				return fmt.Errorf("statuses %v: want at least 2 served and at least 1 refused", codes)
			}
			return nil
		}},
		{name: "a key from the keys file works", run: func(w *world) error {
			return expectN(200)(w.call(w.keyFileA, "run-filea", "gpt-4o-mini", false, "from the file", nil))
		}},
		{name: "editing the keys file revokes and adds keys without a restart", run: func(w *world) error {
			hB := auth.Hash(w.keyFileB)
			before, _ := w.metric("bellwether_keys_reloads")
			if err := os.WriteFile(w.keysFile, []byte("# rotated\nfile-b:"+hB+"\n"), 0o600); err != nil {
				return err
			}
			// Wait for the reload itself (counted in /metrics) rather than
			// hammering the new key, which would count as failed logins.
			if err := eventually(12*time.Second, func() error {
				n, err := w.metric("bellwether_keys_reloads")
				if err != nil || n < before+1 {
					return fmt.Errorf("no reload yet (%v)", n)
				}
				return nil
			}); err != nil {
				return fmt.Errorf("the edited file was never picked up: %w", err)
			}
			if err := expectN(200)(w.call(w.keyFileB, "run-fileb", "gpt-4o-mini", false, "new key", nil)); err != nil {
				return fmt.Errorf("the new key does not work: %w", err)
			}
			r, err := w.call(w.keyFileA, "run-filea2", "gpt-4o-mini", false, "old key", nil)
			if err != nil || (r.status != 401 && r.status != 429) {
				return fmt.Errorf("the revoked key still works: %v %d", err, r.status)
			}
			if err := expectN(200)(w.call(w.keyMain, "run-envkey", "gpt-4o-mini", false, "env key", nil)); err != nil {
				return fmt.Errorf("a key from the environment stopped working: %w", err)
			}
			return nil
		}},
		{name: "a broken keys file is refused and the old keys keep working", run: func(w *world) error {
			if err := os.WriteFile(w.keysFile, []byte("this is not a key\n"), 0o600); err != nil {
				return err
			}
			time.Sleep(6 * time.Second) // longer than the 5s poll
			if err := expectN(200)(w.call(w.keyFileB, "run-fileb2", "gpt-4o-mini", false, "still fine", nil)); err != nil {
				return err
			}
			n, err := w.metric("bellwether_keys_reload_failures")
			if err != nil || n < 1 {
				return fmt.Errorf("the refused reload was not counted (%v, %v)", n, err)
			}
			return nil
		}},
		{name: "serves the dashboard with a locked-down content policy", run: func(w *world) error {
			r, err := w.get(w.api+"/", nil)
			if err := expect(r, err, 200); err != nil {
				return err
			}
			csp := r.header.Get("Content-Security-Policy")
			if !strings.Contains(r.body, "Bellwether") || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") {
				return fmt.Errorf("page or policy wrong (csp %q)", csp)
			}
			return nil
		}},
		{name: "live status shows the blocked run and the exhausted budget", run: func(w *world) error {
			r, err := w.get(w.api+"/v1/status", map[string]string{"X-Bellwether-Key": w.readAll})
			if err := expect(r, err, 200); err != nil {
				return err
			}
			var s struct {
				Projects []struct {
					Project         string `json:"project"`
					BudgetExhausted bool   `json:"budget_exhausted"`
					BlockedRuns     int    `json:"blocked_runs"`
				} `json:"projects"`
			}
			if err := json.Unmarshal([]byte(r.body), &s); err != nil {
				return err
			}
			var budget, loop bool
			for _, p := range s.Projects {
				if p.Project == w.projBudget && p.BudgetExhausted {
					budget = true
				}
				if p.Project == w.projMain && p.BlockedRuns >= 1 {
					loop = true
				}
			}
			if !budget || !loop {
				return fmt.Errorf("budget shown=%v loop shown=%v in %s", budget, loop, r.body)
			}
			return nil
		}},
		{name: "keeps gateway keys and read-only keys apart", run: func(w *world) error {
			if err := expectN(401)(w.get(w.api+"/v1/status", map[string]string{"X-Bellwether-Key": w.keyMain})); err != nil {
				return fmt.Errorf("a gateway key must not read the API: %w", err)
			}
			if err := expectN(401)(w.get(w.api+"/v1/status", nil)); err != nil {
				return fmt.Errorf("no key: %w", err)
			}
			if err := expectN(401)(w.call(w.readAll, "", "gpt-4o-mini", false, "x", nil)); err != nil {
				return fmt.Errorf("a read key must not spend money: %w", err)
			}
			return nil
		}},
		{name: "stores incidents and serves them through the API", needs: "set BELLWETHER_DATABASE_URL to a test database", run: func(w *world) error {
			return eventually(20*time.Second, func() error {
				r, err := w.get(w.api+"/v1/incidents?limit=50", map[string]string{"X-Bellwether-Key": w.readAll})
				if err := expect(r, err, 200); err != nil {
					return err
				}
				if !strings.Contains(r.body, w.projBudget) || !strings.Contains(r.body, "loop_detected") {
					return fmt.Errorf("the incidents are not there yet: %.200s", r.body)
				}
				n, _ := w.metric("bellwether_database_up")
				if n != 1 {
					return fmt.Errorf("database_up = %v", n)
				}
				return nil
			})
		}},
		{name: "answers 429 to an address that keeps sending wrong keys; right key still works", run: func(w *world) error {
			limited := false
			for i := 0; i < 15; i++ {
				r, err := w.call("bw_live_"+strings.Repeat("1", 40), "", "gpt-4o-mini", false, "guess", nil)
				if err != nil {
					return err
				}
				if r.status == 429 {
					limited = true
					break
				}
			}
			if !limited {
				return errors.New("15 wrong keys in a row were never limited")
			}
			return expectN(200)(w.call(w.keyMain, "run-after-limit", "gpt-4o-mini", false, "legit", nil))
		}},
		{name: "shuts down cleanly on SIGTERM without dropping a call in flight", run: func(w *world) error {
			done := make(chan reply, 1)
			errc := make(chan error, 1)
			go func() {
				r, err := w.call(w.keyMain, "run-shutdown", "gpt-4o-mini", false, "in flight at shutdown",
					map[string]string{"X-Selftest-Delay-Ms": "1500"})
				if err != nil {
					errc <- err
					return
				}
				done <- r
			}()
			time.Sleep(300 * time.Millisecond)
			if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				return err
			}
			select {
			case r := <-done:
				if r.status != 200 {
					return fmt.Errorf("the in-flight call got %d", r.status)
				}
			case err := <-errc:
				return fmt.Errorf("the in-flight call was dropped: %w", err)
			case <-time.After(15 * time.Second):
				return errors.New("the in-flight call never finished")
			}
			select {
			case err := <-w.exited:
				w.exited <- err
				if err != nil {
					return fmt.Errorf("exited with an error: %v", err)
				}
			case <-time.After(15 * time.Second):
				return errors.New("the process did not exit within 15s of SIGTERM")
			}
			return nil
		}},
	}
}

// observeChecks run against a gateway started with BELLWETHER_MODE=observe.
func (w *world) observeChecks() []check {
	return []check{
		{name: "never blocks a looping run, even far past the threshold", run: func(w *world) error {
			for i := 1; i <= 10; i++ { // the threshold here is 4
				if err := expectN(200)(w.call(w.keyMain, "run-observe", "gpt-4o-mini", false, "the very same question", nil)); err != nil {
					return fmt.Errorf("call %d: %w", i, err)
				}
			}
			return nil
		}},
		{name: "still sends exactly one alert, and says nothing was blocked", run: func(w *world) error {
			return eventually(8*time.Second, func() error {
				w.hook.mu.Lock()
				defer w.hook.mu.Unlock()
				n := 0
				for _, e := range w.hook.events {
					if e["event"] == "incident" && e["reason"] == "loop_detected" {
						n++
						if m, _ := e["detail"].(string); !strings.Contains(m, "observe mode") {
							return fmt.Errorf("the alert does not say it was observe-only: %q", m)
						}
					}
				}
				if n != 1 {
					return fmt.Errorf("loop alerts = %d, want 1", n)
				}
				return nil
			})
		}},
		{name: "never blocks an over-budget project, but raises the budget alert", run: func(w *world) error {
			for i := 1; i <= 25; i++ {
				if err := expectN(200)(w.call(w.keyBudget, "", "claude-opus-4", false, fmt.Sprintf("expensive %d", i), nil)); err != nil {
					return fmt.Errorf("call %d: %w", i, err)
				}
			}
			return eventually(8*time.Second, func() error {
				n, _ := w.hook.count("incident", "budget_exceeded")
				if n != 1 {
					return fmt.Errorf("budget alerts = %d, want 1", n)
				}
				return nil
			})
		}},
		{name: "status says it is in observe mode", run: func(w *world) error {
			r, err := w.get(w.api+"/v1/status", map[string]string{"X-Bellwether-Key": w.readAll})
			if err := expectN(200)(r, err); err != nil {
				return err
			}
			if !strings.Contains(r.body, `"mode":"observe"`) {
				return fmt.Errorf("status: %s", r.body)
			}
			return nil
		}},
	}
}
