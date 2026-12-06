package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

type fakePruner struct {
	eventsBefore, incidentsBefore time.Time
	eventsN, incidentsN           int64
	err                           error
}

func (f *fakePruner) PruneEvents(ctx context.Context, before time.Time) (int64, error) {
	f.eventsBefore = before
	return f.eventsN, f.err
}
func (f *fakePruner) PruneIncidents(ctx context.Context, before time.Time) (int64, error) {
	f.incidentsBefore = before
	return f.incidentsN, f.err
}

func TestRetentionCutoffsAndCounts(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	fp := &fakePruner{eventsN: 7, incidentsN: 2}
	r := &Retention{DB: fp, Events: 90 * 24 * time.Hour, Incidents: 365 * 24 * time.Hour, Now: func() time.Time { return now }}
	r.Once(context.Background())
	if want := now.AddDate(0, 0, -90); !fp.eventsBefore.Equal(want) {
		t.Errorf("events cutoff %v, want %v", fp.eventsBefore, want)
	}
	if want := now.AddDate(0, 0, -365); !fp.incidentsBefore.Equal(want) {
		t.Errorf("incidents cutoff %v, want %v", fp.incidentsBefore, want)
	}
	if r.EventsDeleted() != 7 || r.IncidentsDeleted() != 2 || r.Failures() != 0 {
		t.Errorf("counts %d %d %d", r.EventsDeleted(), r.IncidentsDeleted(), r.Failures())
	}
}

func TestRetentionZeroKeepsForever(t *testing.T) {
	fp := &fakePruner{eventsN: 5}
	r := &Retention{DB: fp}
	r.Once(context.Background())
	if !fp.eventsBefore.IsZero() || !fp.incidentsBefore.IsZero() {
		t.Fatal("a zero period must delete nothing")
	}
}

func TestRetentionFailureIsCountedNotFatal(t *testing.T) {
	r := &Retention{DB: &fakePruner{err: errors.New("db down")}, Events: time.Hour, Incidents: time.Hour}
	r.Once(context.Background())
	if r.Failures() != 2 {
		t.Fatalf("failures = %d, want 2", r.Failures())
	}
}

func TestRetentionRunStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Retention{DB: &fakePruner{}, Events: time.Hour, Interval: time.Hour}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// Real-database checks (skipped without BELLWETHER_TEST_DATABASE_URL).

func TestPruneEventsInBatches(t *testing.T) {
	s, ctx := fresh(t)
	old := time.Now().Add(-100 * 24 * time.Hour)
	n := pruneBatch + 300 // forces more than one batch
	for i := 0; i < n; i += MaxBatch {
		end := i + MaxBatch
		if end > n {
			end = n
		}
		evs := make([]events.Event, 0, end-i)
		for j := i; j < end; j++ {
			evs = append(evs, ev(fmt.Sprintf("old-%d", j), "p", old, 1))
		}
		if err := s.InsertEvents(ctx, evs); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InsertEvents(ctx, []events.Event{ev("recent", "p", time.Now(), 1)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.PruneEvents(ctx, time.Now().Add(-90*24*time.Hour))
	if err != nil || got != int64(n) {
		t.Fatalf("pruned %d, err %v, want %d", got, err, n)
	}
	if c := count(t, s, ctx); c != 1 {
		t.Fatalf("%d events left, want only the recent one", c)
	}
}

func TestPruneIncidents(t *testing.T) {
	s, ctx := fresh(t)
	if _, err := s.db.ExecContext(ctx, `TRUNCATE incidents`); err != nil {
		t.Fatal(err)
	}
	old, recent := time.Now().Add(-400*24*time.Hour), time.Now()
	for _, at := range []time.Time{old, old, recent} {
		if _, err := s.InsertIncident(ctx, Incident{Time: at, Project: "p", RunKey: "p", Reason: "loop_detected"}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.PruneIncidents(ctx, time.Now().Add(-365*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
}
