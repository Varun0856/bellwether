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

	// Running Migrate again must not add rows: expect exactly one row per
	// migration file, however many there are.
	files, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(files) {
		t.Fatalf("schema_migrations has %d rows, want %d (one per migration file)", n, len(files))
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

func TestIncidentLifecycle(t *testing.T) {
	s, ctx := fresh(t)
	if _, err := s.db.ExecContext(ctx, `TRUNCATE incidents`); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	id, err := s.InsertIncident(ctx, Incident{
		Time: at, Project: "p", RunKey: "p/r1", Reason: "loop_detected", Detail: "10 identical calls",
	})
	if err != nil || id < 1 {
		t.Fatalf("insert: id=%d err=%v", id, err)
	}

	got, err := s.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Project != "p" || got.RunKey != "p/r1" || got.Reason != "loop_detected" ||
		got.Postmortem != "" || got.PostmortemAt != nil || !got.Time.Equal(at) {
		t.Fatalf("unexpected incident: %+v", got)
	}

	if err := s.SetPostmortem(ctx, id, "It looped."); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetIncident(ctx, id)
	if got.Postmortem != "It looped." || got.PostmortemAt == nil {
		t.Fatalf("postmortem not saved: %+v", got)
	}
	if err := s.SetPostmortem(ctx, id+1000, "x"); err == nil {
		t.Fatal("updating a missing incident must fail")
	}
}

func TestRecentEvents(t *testing.T) {
	s, ctx := fresh(t)
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	mk := func(id, run string, min int) events.Event {
		e := ev(id, "p", base.Add(time.Duration(min)*time.Minute), 1)
		e.RunID = run
		return e
	}
	err := s.InsertEvents(ctx, []events.Event{
		mk("e1", "r1", 1), mk("e2", "r1", 2), mk("e3", "r2", 3), mk("e4", "r1", 4), mk("e5", "r1", 5),
		ev("other", "q", base.Add(time.Minute), 1), // different project
		mk("ancient", "r1", -600),                  // before since
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(evs []events.Event) string {
		out := ""
		for _, e := range evs {
			out += e.ID + " "
		}
		return out
	}

	// One run, oldest first.
	got, err := s.RecentEvents(ctx, "p", "r1", base, 100)
	if err != nil || ids(got) != "e1 e2 e4 e5 " {
		t.Fatalf("run r1: %q %v", ids(got), err)
	}
	// No run id: the whole project.
	got, _ = s.RecentEvents(ctx, "p", "", base, 100)
	if ids(got) != "e1 e2 e3 e4 e5 " {
		t.Fatalf("project: %q", ids(got))
	}
	// The limit keeps the latest events, still oldest first.
	got, _ = s.RecentEvents(ctx, "p", "r1", base, 2)
	if ids(got) != "e4 e5 " {
		t.Fatalf("limit: %q", ids(got))
	}
}

func TestListIncidents(t *testing.T) {
	s, ctx := fresh(t)
	if _, err := s.db.ExecContext(ctx, `TRUNCATE incidents`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for i, p := range []string{"a", "b", "a"} {
		_, err := s.InsertIncident(ctx, Incident{
			Time: base.Add(time.Duration(i) * time.Minute), Project: p, RunKey: p + "/r", Reason: "loop_detected",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.ListIncidents(ctx, "", 10)
	if err != nil || len(all) != 3 || all[0].Project != "a" || !all[0].Time.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("all: %+v %v", all, err)
	}
	onlyA, _ := s.ListIncidents(ctx, "a", 10)
	if len(onlyA) != 2 || onlyA[0].Project != "a" || onlyA[1].Project != "a" {
		t.Fatalf("project filter: %+v", onlyA)
	}
	limited, _ := s.ListIncidents(ctx, "", 1)
	if len(limited) != 1 {
		t.Fatalf("limit: %d", len(limited))
	}
}

func TestDailyUsage(t *testing.T) {
	s, ctx := fresh(t)
	day := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	mk := func(id, project string, at time.Time, status int, errType string, cost int64, costKnown bool) events.Event {
		e := ev(id, project, at, cost)
		e.Status, e.ErrorType, e.CostKnown = status, errType, costKnown
		e.UsageKnown = status < 400 // failed calls report no usage
		return e
	}
	err := s.InsertEvents(ctx, []events.Event{
		mk("old", "a", day.Add(-time.Hour), 200, "", 999, true), // before since
		mk("a1", "a", day.Add(time.Hour), 200, "", 100, true),
		mk("a2", "a", day.Add(2*time.Hour), 200, "", 50, false), // estimated
		mk("a3", "a", day.Add(3*time.Hour), 500, "server_error", 0, false),
		mk("a4", "a", day.Add(4*time.Hour), 429, "bellwether_budget_exceeded", 0, false),
		mk("a5", "a", day.Add(30*time.Hour), 200, "", 7, true), // next day
		mk("b1", "b", day.Add(time.Hour), 200, "", 5, true),
	})
	if err != nil {
		t.Fatal(err)
	}

	all, err := s.DailyUsage(ctx, "", day)
	if err != nil || len(all) != 3 {
		t.Fatalf("rows: %+v %v", all, err)
	}
	// Newest day first, then project name.
	if all[0].Day != "2026-12-05" || all[0].Project != "a" || all[0].Calls != 1 || all[0].CostMicros != 7 {
		t.Fatalf("first row: %+v", all[0])
	}
	a := all[1]
	if a.Day != "2026-12-04" || a.Project != "a" || a.Calls != 4 || a.CostMicros != 150 ||
		a.BlockedCalls != 1 || a.ErrorCalls != 1 || a.EstimatedCalls != 1 ||
		a.InputTokens != 40 || a.OutputTokens != 20 {
		t.Fatalf("project a: %+v", a)
	}
	onlyB, _ := s.DailyUsage(ctx, "b", day)
	if len(onlyB) != 1 || onlyB[0].Project != "b" {
		t.Fatalf("project filter: %+v", onlyB)
	}
}
