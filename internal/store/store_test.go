package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

// These tests need a real Postgres. Point BELLWETHER_TEST_DATABASE_URL at a
// throwaway database (they empty the events table). Without it they are skipped.
func fresh(t *testing.T) (*Store, context.Context) {
	t.Helper()
	dsn := os.Getenv("BELLWETHER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BELLWETHER_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `TRUNCATE events`); err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

func ev(id, project string, at time.Time, cost int64) events.Event {
	return events.Event{
		ID: id, Time: at, Project: project, Provider: "openai", Method: "POST",
		Path: "/v1/chat/completions", Model: "gpt-4o-mini", Status: 200,
		Input: 10, Output: 5, UsageKnown: true, CostMicros: cost, CostKnown: true,
	}
}

func count(t *testing.T, s *Store, ctx context.Context) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigrateIsRepeatable(t *testing.T) {
	s, ctx := fresh(t)
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate run %d: %v", i+2, err)
		}
	}
	var n int
	s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n)
	if n != 1 {
		t.Fatalf("schema_migrations has %d rows, want 1", n)
	}
}

func TestInsertStoresAllFields(t *testing.T) {
	s, ctx := fresh(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	in := events.Event{
		ID: "call_1", Time: now, Project: "p", Provider: "anthropic", Method: "POST",
		Path: "/v1/messages", Model: "claude-sonnet-4", Status: 429, DurationMS: 12, TTFBMS: 3,
		Stream: true, Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, UsageKnown: true,
		CostMicros: 99, CostKnown: true, RunID: "r1", ErrorType: "rate_limit_error",
		Aborted: true, Truncated: true, BytesServed: 55,
	}
	if err := s.InsertEvents(ctx, []events.Event{in}); err != nil {
		t.Fatal(err)
	}
	var out events.Event
	err := s.db.QueryRowContext(ctx, `SELECT id, time, project, provider, method, path, model, status,
		duration_ms, ttfb_ms, stream, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		usage_known, cost_micros, cost_known, run_id, error_type, aborted, truncated, bytes_served
		FROM events WHERE id = 'call_1'`).Scan(
		&out.ID, &out.Time, &out.Project, &out.Provider, &out.Method, &out.Path, &out.Model, &out.Status,
		&out.DurationMS, &out.TTFBMS, &out.Stream, &out.Input, &out.Output, &out.CacheRead, &out.CacheWrite,
		&out.UsageKnown, &out.CostMicros, &out.CostKnown, &out.RunID, &out.ErrorType, &out.Aborted,
		&out.Truncated, &out.BytesServed)
	if err != nil {
		t.Fatal(err)
	}
	out.Time = out.Time.UTC()
	if out != in {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", out, in)
	}
}

func TestInsertIsIdempotent(t *testing.T) {
	s, ctx := fresh(t)
	batch := []events.Event{ev("a", "p", time.Now(), 1), ev("b", "p", time.Now(), 1)}
	for i := 0; i < 3; i++ {
		if err := s.InsertEvents(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, ctx); n != 2 {
		t.Fatalf("rows = %d, want 2 (retries must not duplicate)", n)
	}
}

func TestInsertSplitsLargeBatches(t *testing.T) {
	s, ctx := fresh(t)
	var batch []events.Event
	for i := 0; i < 2*MaxBatch+500; i++ {
		batch = append(batch, ev(fmt.Sprintf("e%d", i), "p", time.Now(), 1))
	}
	if err := s.InsertEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, ctx); n != len(batch) {
		t.Fatalf("rows = %d, want %d", n, len(batch))
	}
}

func TestInsertEmptyIsFine(t *testing.T) {
	s, ctx := fresh(t)
	if err := s.InsertEvents(ctx, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSpendSince(t *testing.T) {
	s, ctx := fresh(t)
	midnight := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	err := s.InsertEvents(ctx, []events.Event{
		ev("old", "a", midnight.Add(-time.Hour), 1000), // yesterday: excluded
		ev("a1", "a", midnight.Add(time.Hour), 100),
		ev("a2", "a", midnight.Add(2*time.Hour), 50),
		ev("b1", "b", midnight.Add(time.Hour), 7),
		ev("free", "c", midnight.Add(time.Hour), 0), // no cost: not listed
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SpendSince(ctx, midnight)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a"] != 150 || got["b"] != 7 {
		t.Fatalf("spend = %v", got)
	}
}

func TestVersionOf(t *testing.T) {
	if v, err := versionOf("012_add_things.sql"); err != nil || v != 12 {
		t.Fatalf("got %d, %v", v, err)
	}
	for _, bad := range []string{"events.sql", "abc_x.sql", "000_x.sql"} {
		if _, err := versionOf(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}
