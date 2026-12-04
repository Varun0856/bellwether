package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

// fakeDB stands in for Postgres so these tests need no database.
type fakeDB struct {
	mu         sync.Mutex
	batches    [][]events.Event
	calls      int
	failFirst  int           // fail this many initial calls
	alwaysFail bool          // fail every call
	block      chan struct{} // when set, calls wait until it is closed
}

func (f *fakeDB) InsertEvents(ctx context.Context, evs []events.Event) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.alwaysFail || f.calls <= f.failFirst {
		return errors.New("db down")
	}
	f.batches = append(f.batches, append([]events.Event(nil), evs...)) // copy: the writer reuses evs
	return nil
}

func (f *fakeDB) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.batches {
		n += len(b)
	}
	return n
}

func (f *fakeDB) sizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, b := range f.batches {
		out = append(out, len(b))
	}
	return out
}

func startWriter(db Inserter, opts WriterOptions) *Writer {
	opts.Backoff = time.Millisecond // keep retry tests fast
	w := NewWriter(db, opts, nil)
	w.Start()
	return w
}

func closeWriter(w *Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.Close(ctx)
}

func TestBatchesBySizeAndSavesRemainderOnClose(t *testing.T) {
	db := &fakeDB{}
	w := startWriter(db, WriterOptions{BatchSize: 3, FlushEvery: time.Hour})
	for i := 0; i < 7; i++ {
		w.Write(events.Event{ID: "e"})
	}
	closeWriter(w)

	got := db.sizes()
	if len(got) != 3 || got[0] != 3 || got[1] != 3 || got[2] != 1 {
		t.Fatalf("batch sizes = %v, want [3 3 1]", got)
	}
	if w.Written() != 7 {
		t.Fatalf("written = %d", w.Written())
	}
}

func TestFlushesPartialBatchOnInterval(t *testing.T) {
	db := &fakeDB{}
	w := startWriter(db, WriterOptions{BatchSize: 100, FlushEvery: 20 * time.Millisecond})
	defer closeWriter(w)

	w.Write(events.Event{ID: "a"})
	w.Write(events.Event{ID: "b"})

	deadline := time.Now().Add(2 * time.Second)
	for db.total() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if db.total() != 2 {
		t.Fatal("a partial batch must be saved after the flush interval, without waiting for Close")
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	db := &fakeDB{failFirst: 2}
	w := startWriter(db, WriterOptions{BatchSize: 10, FlushEvery: time.Hour, Attempts: 4})
	w.Write(events.Event{ID: "a"})
	closeWriter(w)

	if db.calls != 3 || w.Written() != 1 || w.Failed() != 0 {
		t.Fatalf("calls=%d written=%d failed=%d", db.calls, w.Written(), w.Failed())
	}
}

func TestGivesUpAfterAttempts(t *testing.T) {
	db := &fakeDB{alwaysFail: true}
	w := startWriter(db, WriterOptions{BatchSize: 10, FlushEvery: time.Hour, Attempts: 3})
	for i := 0; i < 4; i++ {
		w.Write(events.Event{ID: "e"})
	}
	closeWriter(w)

	if db.calls != 3 || w.Failed() != 4 || w.Written() != 0 {
		t.Fatalf("calls=%d failed=%d written=%d", db.calls, w.Failed(), w.Written())
	}
}

func TestWriteNeverBlocksWhenDatabaseIsStuck(t *testing.T) {
	db := &fakeDB{block: make(chan struct{})} // every insert hangs until released
	w := startWriter(db, WriterOptions{BatchSize: 1, FlushEvery: time.Hour, Buffer: 5})

	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			w.Write(events.Event{ID: "e"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Write blocked while the database was stuck")
	}
	if w.Dropped() == 0 {
		t.Fatal("overflowing events must be counted as dropped")
	}

	close(db.block) // database recovers
	closeWriter(w)
	if total := w.Written() + w.Failed() + w.Dropped(); total != 100 {
		t.Fatalf("every event must be accounted for: written+failed+dropped = %d, want 100", total)
	}
}

func TestWriteAfterCloseIsRejected(t *testing.T) {
	db := &fakeDB{}
	w := startWriter(db, WriterOptions{})
	closeWriter(w)
	w.Write(events.Event{ID: "late"}) // must not panic
	if w.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", w.Dropped())
	}
	closeWriter(w) // closing twice must also be safe
}

func TestDefaultsApplied(t *testing.T) {
	w := NewWriter(&fakeDB{}, WriterOptions{BatchSize: 99999}, nil)
	if w.opts.BatchSize != 500 || w.opts.Attempts != 4 || w.opts.Buffer != 10000 {
		t.Fatalf("unexpected defaults: %+v", w.opts)
	}
}
