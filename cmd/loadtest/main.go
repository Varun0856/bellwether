// Command loadtest measures what a Bellwether gateway costs: how many calls
// per second it carries and how much latency it adds.
//
// The honest way to measure "added latency" is to run the same test twice, once
// straight at a fake provider and once through the gateway in front of that
// same provider, then compare. The "fake" subcommand serves that provider:
//
//	loadtest fake -addr 127.0.0.1:5555 -latency 20ms
//	loadtest -url http://127.0.0.1:5555/openai/v1/chat/completions -c 50 -d 20s
//	loadtest -url http://127.0.0.1:8080/openai/v1/chat/completions -key bw_live_... -c 50 -d 20s
//
// Every request gets a unique body and run id, so the gateway's loop detector
// never mistakes the test for a stuck agent.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Varun0856/bellwether/internal/demo"
)

// Config describes one load test.
type Config struct {
	URL         string
	Key         string
	Concurrency int           // workers (closed loop) or maximum calls in flight (open loop)
	Duration    time.Duration // measured time, after warmup
	Warmup      time.Duration // sent but not measured: connections open, caches fill
	Rate        float64       // calls per second; 0 = closed loop (as fast as possible)
	Stream      bool
	Model       string
}

// Result is what a test measured. Only calls that began after the warmup count.
type Result struct {
	Mode      string
	Sent      int
	OK        int
	Failed    int // transport errors: no HTTP response
	Dropped   int // open loop only: due to start but max in flight was reached
	Status    map[int]int
	Total     []time.Duration // start (intended start, open loop) to the last byte
	FirstByte []time.Duration // start to response headers
	Elapsed   time.Duration
}

type sample struct {
	status       int
	total, first time.Duration
	err          bool
}

// Run executes the test. It returns when the duration (plus warmup) has passed
// and all started calls have finished, or when ctx ends.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.URL == "" || cfg.Concurrency < 1 || cfg.Duration <= 0 {
		return nil, fmt.Errorf("need a url, concurrency >= 1 and a positive duration")
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-4o-mini"
	}
	client := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        cfg.Concurrency * 2,
			MaxIdleConnsPerHost: cfg.Concurrency * 2,
			MaxConnsPerHost:     cfg.Concurrency * 2,
			IdleConnTimeout:     90 * time.Second,
		},
	}
	defer client.CloseIdleConnections()

	var seq atomic.Int64
	one := func(intended time.Time) sample {
		n := seq.Add(1)
		body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"load test call %d"}]}`, cfg.Model, cfg.Stream, n)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, strings.NewReader(body))
		if err != nil {
			return sample{err: true}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Bellwether-Run-Id", fmt.Sprintf("loadtest-%d", n))
		if cfg.Key != "" {
			req.Header.Set("X-Bellwether-Key", cfg.Key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return sample{err: true}
		}
		first := time.Since(intended)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return sample{status: resp.StatusCode, total: time.Since(intended), first: first}
	}

	start := time.Now()
	measureFrom := start.Add(cfg.Warmup)
	end := measureFrom.Add(cfg.Duration)

	res := &Result{Status: map[int]int{}}
	var mu sync.Mutex
	record := func(intended time.Time, s sample) {
		if intended.Before(measureFrom) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		res.Sent++
		switch {
		case s.err:
			res.Failed++
		default:
			res.Status[s.status]++
			if s.status >= 200 && s.status < 300 {
				res.OK++
			}
			res.Total = append(res.Total, s.total)
			res.FirstByte = append(res.FirstByte, s.first)
		}
	}

	var wg sync.WaitGroup
	if cfg.Rate <= 0 {
		res.Mode = fmt.Sprintf("closed loop, %d workers", cfg.Concurrency)
		for i := 0; i < cfg.Concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(end) && ctx.Err() == nil {
					t := time.Now()
					record(t, one(t))
				}
			}()
		}
	} else {
		res.Mode = fmt.Sprintf("open loop, %.0f calls/s, at most %d in flight", cfg.Rate, cfg.Concurrency)
		// Calls are due at fixed times whether or not earlier ones finished, and
		// latency is measured from the due time. Measuring from the actual send
		// time instead would hide stalls: a slow server would make the test slow
		// down with it and look better than it is.
		sem := make(chan struct{}, cfg.Concurrency)
		interval := time.Duration(float64(time.Second) / cfg.Rate)
		for i := 0; ; i++ {
			due := start.Add(time.Duration(i) * interval)
			if !due.Before(end) || ctx.Err() != nil {
				break
			}
			if d := time.Until(due); d > 0 {
				select {
				case <-time.After(d):
				case <-ctx.Done():
				}
			}
			select {
			case sem <- struct{}{}:
				wg.Add(1)
				go func(due time.Time) {
					defer wg.Done()
					defer func() { <-sem }()
					record(due, one(due))
				}(due)
			default:
				if !due.Before(measureFrom) {
					mu.Lock()
					res.Dropped++
					mu.Unlock()
				}
			}
		}
	}
	wg.Wait()
	res.Elapsed = cfg.Duration
	return res, nil
}

// Percentile returns the p-th percentile (0 < p <= 100) of the samples.
func Percentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), samples...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(float64(len(s))*p/100+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// Summary is the JSON form of a result.
type Summary struct {
	Mode        string             `json:"mode"`
	Sent        int                `json:"sent"`
	OK          int                `json:"ok"`
	Failed      int                `json:"failed"`
	Dropped     int                `json:"dropped"`
	Status      map[int]int        `json:"status"`
	PerSecond   float64            `json:"calls_per_second"`
	TotalMs     map[string]float64 `json:"total_ms"`
	FirstByteMs map[string]float64 `json:"first_byte_ms"`
}

func quantiles(s []time.Duration) map[string]float64 {
	return map[string]float64{
		"p50": ms(Percentile(s, 50)), "p90": ms(Percentile(s, 90)), "p99": ms(Percentile(s, 99)),
		"p99.9": ms(Percentile(s, 99.9)), "max": ms(Percentile(s, 100)),
	}
}

// Summarize turns a result into numbers ready to print or compare.
func (r *Result) Summarize() Summary {
	per := 0.0
	if r.Elapsed > 0 {
		per = float64(r.Sent) / r.Elapsed.Seconds()
	}
	return Summary{Mode: r.Mode, Sent: r.Sent, OK: r.OK, Failed: r.Failed, Dropped: r.Dropped,
		Status: r.Status, PerSecond: per, TotalMs: quantiles(r.Total), FirstByteMs: quantiles(r.FirstByte)}
}

func (s Summary) print(w io.Writer, url string) {
	fmt.Fprintf(w, "target      %s\nmode        %s\n", url, s.Mode)
	fmt.Fprintf(w, "calls       %d sent, %d succeeded (2xx), %d transport errors, %d dropped\n", s.Sent, s.OK, s.Failed, s.Dropped)
	codes := make([]int, 0, len(s.Status))
	for c := range s.Status {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%d: %d", c, s.Status[c]))
	}
	fmt.Fprintf(w, "status      %s\nthroughput  %.0f calls/s\n", strings.Join(parts, ", "), s.PerSecond)
	row := func(name string, m map[string]float64) {
		fmt.Fprintf(w, "%-11s p50 %.2f   p90 %.2f   p99 %.2f   p99.9 %.2f   max %.2f ms\n",
			name, m["p50"], m["p90"], m["p99"], m["p99.9"], m["max"])
	}
	row("latency", s.TotalMs)
	row("first byte", s.FirstByteMs)
	if s.Dropped > 0 {
		fmt.Fprintf(w, "note        %d calls were due while the maximum in flight was already reached: the target cannot keep up with this rate\n", s.Dropped)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fake" {
		fakeMain(os.Args[2:])
		return
	}
	fs := flag.NewFlagSet("loadtest", flag.ExitOnError)
	var cfg Config
	var asJSON bool
	fs.StringVar(&cfg.URL, "url", "", "full URL to POST to, e.g. http://127.0.0.1:8080/openai/v1/chat/completions")
	fs.StringVar(&cfg.Key, "key", "", "Bellwether key (bw_live_...), sent as X-Bellwether-Key")
	fs.IntVar(&cfg.Concurrency, "c", 50, "workers (closed loop) or maximum calls in flight (with -rate)")
	fs.DurationVar(&cfg.Duration, "d", 20*time.Second, "measured duration")
	fs.DurationVar(&cfg.Warmup, "warmup", 3*time.Second, "extra time before measuring starts")
	fs.Float64Var(&cfg.Rate, "rate", 0, "calls per second (open loop); 0 = as fast as possible (closed loop)")
	fs.BoolVar(&cfg.Stream, "stream", false, "request streaming responses")
	fs.StringVar(&cfg.Model, "model", "gpt-4o-mini", "model name in the request")
	fs.BoolVar(&asJSON, "json", false, "print the result as JSON")
	_ = fs.Parse(os.Args[1:])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := Run(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	sum := res.Summarize()
	if asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(sum)
		return
	}
	sum.print(os.Stdout, cfg.URL)
}

// fakeMain serves the demo's fake provider so there is something to measure
// against that costs nothing and never leaves the machine.
func fakeMain(args []string) {
	fs := flag.NewFlagSet("fake", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:5555", "listen address")
	latency := fs.Duration("latency", 20*time.Millisecond, "how long each reply takes")
	_ = fs.Parse(args)
	fmt.Printf("fake provider on http://%s (reply latency %s). Point BELLWETHER_UPSTREAM_OPENAI at it and set BELLWETHER_ALLOW_INSECURE_UPSTREAM=true.\n", *addr, *latency)
	srv := &http.Server{Addr: *addr, Handler: demo.Provider{Latency: *latency}, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
