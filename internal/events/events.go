// Package events carries a record of every proxied call from the gateway to
// whatever consumes it (logs now; the detection and alerting workers later).
//
// The rule that shapes this package: emitting an event must never slow down or
// fail a customer's request. Emit is non-blocking, and when the buffer is full
// the event is dropped and counted rather than the request waiting.
package events

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Event describes one proxied call. It holds metadata only: never prompts,
// completions, or provider keys.
type Event struct {
	ID          string    `json:"id"`
	Time        time.Time `json:"time"`
	Project     string    `json:"project"`
	Provider    string    `json:"provider"`
	Method      string    `json:"method"`
	Path        string    `json:"path"`
	Model       string    `json:"model,omitempty"`
	Status      int       `json:"status"`
	DurationMS  int64     `json:"duration_ms"`
	TTFBMS      int64     `json:"ttfb_ms"`
	Stream      bool      `json:"stream"`
	Input       int64     `json:"input_tokens"`
	Output      int64     `json:"output_tokens"`
	CacheRead   int64     `json:"cache_read_tokens"`
	CacheWrite  int64     `json:"cache_write_tokens"`
	UsageKnown  bool      `json:"usage_known"`
	CostMicros  int64     `json:"cost_micros"`
	CostKnown   bool      `json:"cost_known"`
	RunID       string    `json:"run_id,omitempty"`
	ErrorType   string    `json:"error_type,omitempty"`
	Aborted     bool      `json:"aborted,omitempty"`   // client or upstream ended the response early
	Truncated   bool      `json:"truncated,omitempty"` // body too large to read usage from
	BytesServed int64     `json:"bytes_served"`
}

// Sink consumes events. Implementations run on a single goroutine.
type Sink interface {
	Write(Event)
}

// Bus is a bounded, non-blocking event queue.
type Bus struct {
	ch      chan Event
	sinks   []Sink
	dropped atomic.Int64
	wg      sync.WaitGroup
	once    sync.Once
	mu      sync.RWMutex // guards closed against send-on-closed-channel
	closed  bool
}

// NewBus creates a bus with the given buffer size.
func NewBus(buffer int, sinks ...Sink) *Bus {
	if buffer < 1 {
		buffer = 1
	}
	return &Bus{ch: make(chan Event, buffer), sinks: sinks}
}

// Start launches the consumer goroutine.
func (b *Bus) Start() {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		for ev := range b.ch {
			b.dispatch(ev)
		}
	}()
}

func (b *Bus) dispatch(ev Event) {
	for _, s := range b.sinks {
		func() {
			defer func() { _ = recover() }() // a broken sink must not kill the bus
			s.Write(ev)
		}()
	}
}

// Emit queues an event without ever blocking. It reports whether the event was
// accepted.
func (b *Bus) Emit(ev Event) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		b.dropped.Add(1)
		return false
	}
	select {
	case b.ch <- ev:
		return true
	default:
		b.dropped.Add(1)
		return false
	}
}

// Dropped returns how many events were discarded.
func (b *Bus) Dropped() int64 { return b.dropped.Load() }

// Close stops accepting events and drains the queue, waiting until ctx expires.
func (b *Bus) Close(ctx context.Context) {
	b.once.Do(func() {
		b.mu.Lock()
		b.closed = true
		close(b.ch)
		b.mu.Unlock()
	})
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// JSONLSink writes one JSON object per line.
type JSONLSink struct {
	mu  sync.Mutex
	enc *json.Encoder
}

// NewJSONLSink returns a sink writing to w.
func NewJSONLSink(w io.Writer) *JSONLSink { return &JSONLSink{enc: json.NewEncoder(w)} }

// Write implements Sink.
func (s *JSONLSink) Write(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(ev)
}
