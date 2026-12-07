package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 100; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	for p, want := range map[float64]time.Duration{50: 50 * time.Millisecond, 90: 90 * time.Millisecond, 99: 99 * time.Millisecond, 100: 100 * time.Millisecond} {
		if got := Percentile(s, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("no samples must give 0")
	}
	if got := Percentile([]time.Duration{time.Second}, 99.9); got != time.Second {
		t.Errorf("single sample: %v", got)
	}
}

type recorder struct {
	mu   sync.Mutex
	runs map[string]bool
	keys map[string]bool
}

func newServer(t *testing.T, delay time.Duration, status int) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{runs: map[string]bool{}, keys: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.runs[r.Header.Get("X-Bellwether-Run-Id")] = true
		rec.keys[r.Header.Get("X-Bellwether-Key")] = true
		rec.mu.Unlock()
		time.Sleep(delay)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestClosedLoopCountsCallsAndSendsUniqueRunIDs(t *testing.T) {
	srv, rec := newServer(t, 5*time.Millisecond, 200)
	res, err := Run(context.Background(), Config{URL: srv.URL, Key: "k", Concurrency: 4, Duration: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent < 20 || res.OK != res.Sent || res.Failed != 0 || res.Status[200] != res.Sent {
		t.Fatalf("%+v", res)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.runs) < res.Sent {
		t.Fatalf("%d distinct run ids for %d calls: each call needs its own, or the loop detector would trip", len(rec.runs), res.Sent)
	}
	if !rec.keys["k"] {
		t.Fatal("the key must be sent")
	}
	if p50 := Percentile(res.Total, 50); p50 < 5*time.Millisecond || p50 > 100*time.Millisecond {
		t.Fatalf("p50 = %v", p50)
	}
}

func TestOpenLoopHitsTheRequestedRate(t *testing.T) {
	srv, _ := newServer(t, 2*time.Millisecond, 200)
	res, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 50, Duration: 500 * time.Millisecond, Rate: 100})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent < 40 || res.Sent > 55 || res.Dropped != 0 {
		t.Fatalf("sent %d (want about 50), dropped %d", res.Sent, res.Dropped)
	}
}

func TestOpenLoopMeasuresFromTheDueTimeSoStallsShowUp(t *testing.T) {
	// A server that takes 100ms with room for only 2 calls in flight, asked for
	// 100 calls/s, cannot keep up. Calls past the cap must be reported as
	// dropped, not hidden.
	srv, _ := newServer(t, 100*time.Millisecond, 200)
	res, err := Run(context.Background(), Config{URL: srv.URL, Concurrency: 2, Duration: 600 * time.Millisecond, Rate: 100})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dropped == 0 {
		t.Fatal("an overloaded target must show dropped calls")
	}
}

func TestNon2xxIsCountedByStatusAndTransportErrorsAreSeparate(t *testing.T) {
	srv, _ := newServer(t, time.Millisecond, 429)
	res, _ := Run(context.Background(), Config{URL: srv.URL, Concurrency: 2, Duration: 200 * time.Millisecond})
	if res.OK != 0 || res.Status[429] != res.Sent || res.Sent == 0 {
		t.Fatalf("%+v", res)
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	res, _ = Run(context.Background(), Config{URL: url, Concurrency: 2, Duration: 200 * time.Millisecond})
	if res.Failed != res.Sent || res.Sent == 0 || len(res.Status) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestWarmupCallsAreNotMeasured(t *testing.T) {
	srv, _ := newServer(t, time.Millisecond, 200)
	res, _ := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 100 * time.Millisecond, Warmup: 300 * time.Millisecond})
	if res.Sent > 130 { // 1 worker, ~1ms per call: only the last ~100ms may count
		t.Fatalf("sent %d: warmup calls leaked into the result", res.Sent)
	}
}

func TestRunRejectsBadConfig(t *testing.T) {
	for _, c := range []Config{{}, {URL: "http://x", Concurrency: 0, Duration: time.Second}, {URL: "http://x", Concurrency: 1}} {
		if _, err := Run(context.Background(), c); err == nil {
			t.Errorf("%+v must be rejected", c)
		}
	}
}

func TestSummaryPrints(t *testing.T) {
	r := &Result{Mode: "closed loop, 1 workers", Sent: 10, OK: 10, Status: map[int]int{200: 10}, Elapsed: time.Second,
		Total: []time.Duration{time.Millisecond}, FirstByte: []time.Duration{time.Millisecond}}
	var b strings.Builder
	r.Summarize().print(&b, "http://x")
	for _, want := range []string{"10 sent", "200: 10", "10 calls/s", "p99"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
}
