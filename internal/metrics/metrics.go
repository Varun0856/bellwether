// Package metrics is a tiny Prometheus-text-format counter registry. It avoids
// a dependency because the gateway needs only counters and one gauge.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds counters keyed by name and label set.
type Registry struct {
	mu       sync.RWMutex
	counters map[string]*atomic.Int64
	help     map[string]string
	gauges   map[string]func() int64
}

// New creates an empty registry.
func New() *Registry {
	return &Registry{
		counters: map[string]*atomic.Int64{},
		help:     map[string]string{},
		gauges:   map[string]func() int64{},
	}
}

// Describe sets the help text for a metric name.
func (r *Registry) Describe(name, help string) {
	r.mu.Lock()
	r.help[name] = help
	r.mu.Unlock()
}

// Add increments a counter. labels is an even-length list of key, value pairs.
func (r *Registry) Add(name string, delta int64, labels ...string) {
	key := name + format(labels)
	r.mu.RLock()
	c := r.counters[key]
	r.mu.RUnlock()
	if c == nil {
		r.mu.Lock()
		if c = r.counters[key]; c == nil {
			c = new(atomic.Int64)
			r.counters[key] = c
		}
		r.mu.Unlock()
	}
	c.Add(delta)
}

// Gauge registers a value read at scrape time.
func (r *Registry) Gauge(name string, fn func() int64) {
	r.mu.Lock()
	r.gauges[name] = fn
	r.mu.Unlock()
}

// Value returns a counter's current value (used by tests).
func (r *Registry) Value(name string, labels ...string) int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if c := r.counters[name+format(labels)]; c != nil {
		return c.Load()
	}
	return 0
}

// Write renders all metrics in Prometheus text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	lines := make([]string, 0, len(r.counters)+len(r.gauges))
	seen := map[string]bool{}
	var out strings.Builder
	keys := make([]string, 0, len(r.counters))
	for k := range r.counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		name := k
		if i := strings.IndexByte(k, '{'); i >= 0 {
			name = k[:i]
		}
		if !seen[name] {
			seen[name] = true
			if h := r.help[name]; h != "" {
				fmt.Fprintf(&out, "# HELP %s %s\n", name, h)
			}
			fmt.Fprintf(&out, "# TYPE %s counter\n", name)
		}
		fmt.Fprintf(&out, "%s %d\n", k, r.counters[k].Load())
	}
	gnames := make([]string, 0, len(r.gauges))
	for n := range r.gauges {
		gnames = append(gnames, n)
	}
	sort.Strings(gnames)
	for _, n := range gnames {
		if h := r.help[n]; h != "" {
			fmt.Fprintf(&out, "# HELP %s %s\n", n, h)
		}
		fmt.Fprintf(&out, "# TYPE %s gauge\n%s %d\n", n, n, r.gauges[n]())
	}
	_ = lines
	_, _ = io.WriteString(w, out.String())
}

// Handler serves the registry over HTTP.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		r.Write(w)
	})
}

func format(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(labels); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, labels[i], escape(labels[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}
