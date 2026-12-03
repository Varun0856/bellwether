package events

import (
	"context"
	"sync"
	"testing"
	"time"
)

type collect struct {
	mu  sync.Mutex
	got []Event
}

func (c *collect) Write(e Event) { c.mu.Lock(); c.got = append(c.got, e); c.mu.Unlock() }

func TestEmitNeverBlocksWhenFull(t *testing.T) {
	b := NewBus(2) // consumer not started: the queue fills up
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			b.Emit(Event{})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Emit blocked on a full queue")
	}
	if b.Dropped() != 98 {
		t.Fatalf("dropped = %d, want 98", b.Dropped())
	}
}

func TestDrainOnClose(t *testing.T) {
	c := &collect{}
	b := NewBus(100, c)
	b.Start()
	for i := 0; i < 50; i++ {
		b.Emit(Event{Status: i})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.Close(ctx)
	if len(c.got) != 50 {
		t.Fatalf("got %d events, want 50", len(c.got))
	}
	if b.Emit(Event{}) {
		t.Fatal("Emit after Close must be rejected, not panic")
	}
}

type panicky struct{}

func (panicky) Write(Event) { panic("boom") }

func TestBrokenSinkDoesNotKillBus(t *testing.T) {
	c := &collect{}
	b := NewBus(10, panicky{}, c)
	b.Start()
	b.Emit(Event{})
	b.Emit(Event{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.Close(ctx)
	if len(c.got) != 2 {
		t.Fatalf("later sinks must still receive events, got %d", len(c.got))
	}
}
