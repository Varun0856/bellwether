// Package store persists events in PostgreSQL.
//
// The gateway never waits for this package: events reach it through a
// background writer, and the request path does not touch the database.
package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver

	"github.com/Varun0856/bellwether/internal/events"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationLockID is an arbitrary number shared by every Bellwether process,
// so two gateways starting at once do not run migrations at the same time.
const migrationLockID = 727274

const (
	// MaxBatch is the most events written in one INSERT. Postgres allows
	// 65535 parameters per statement and each event uses 23.
	MaxBatch     = 1000
	eventColumns = 23
)

// Store is a connection pool to the Bellwether database.
type Store struct {
	db *sql.DB
}

// New prepares a connection pool without contacting the database, so a
// database that is down at startup does not stop Bellwether from starting.
// Connections are made on first use and re-made after failures.
func New(dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	return &Store{db: db}, nil
}

// Open is New plus a check that the database answers.
func Open(ctx context.Context, dsn string) (*Store, error) {
	s, err := New(dsn)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.Ping(pingCtx); err != nil {
		_ = s.db.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return s, nil
}

// Ping checks that the database answers right now.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Close releases the connection pool.
func (s *Store) Close() error { return s.db.Close() }

// Migrate applies every migration that has not run yet, in order. It is safe
// to call on every startup and from several processes at once.
func (s *Store) Migrate(ctx context.Context) error {
	// One dedicated connection: the advisory lock belongs to the session.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return fmt.Errorf("migrate: take lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLockID)
	}()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer     PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	applied := map[int]bool{}
	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("migrate: read applied versions: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("migrate: read applied versions: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("migrate: read applied versions: %w", err)
	}
	rows.Close()

	files, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("migrate: list migrations: %w", err)
	}
	type migration struct {
		version int
		name    string
	}
	var migrations []migration
	for _, f := range files {
		v, err := versionOf(f.Name())
		if err != nil {
			return err
		}
		migrations = append(migrations, migration{v, f.Name()})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		body, err := migrationFiles.ReadFile("migrations/" + m.name)
		if err != nil {
			return fmt.Errorf("migrate: read %s: %w", m.name, err)
		}
		// Each migration and its bookkeeping row commit together or not at all.
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate: %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate: %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, m.version); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate: %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate: %s: %w", m.name, err)
		}
	}
	return nil
}

// versionOf reads the number from a file name like "001_events.sql".
func versionOf(name string) (int, error) {
	prefix, _, ok := strings.Cut(name, "_")
	if !ok {
		return 0, fmt.Errorf("migration %q must be named like 001_description.sql", name)
	}
	v, err := strconv.Atoi(prefix)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("migration %q must start with a positive number", name)
	}
	return v, nil
}

// InsertEvents writes events in batches. It is idempotent: an event whose id
// already exists is skipped, so retrying after a failure never duplicates rows.
func (s *Store) InsertEvents(ctx context.Context, evs []events.Event) error {
	for len(evs) > 0 {
		n := len(evs)
		if n > MaxBatch {
			n = MaxBatch
		}
		if err := s.insertBatch(ctx, evs[:n]); err != nil {
			return err
		}
		evs = evs[n:]
	}
	return nil
}

func (s *Store) insertBatch(ctx context.Context, evs []events.Event) error {
	var q strings.Builder
	q.WriteString(`INSERT INTO events (id, time, project, provider, method, path, model, status,
		duration_ms, ttfb_ms, stream, input_tokens, output_tokens, cache_read_tokens,
		cache_write_tokens, usage_known, cost_micros, cost_known, run_id, error_type,
		aborted, truncated, bytes_served) VALUES `)

	args := make([]any, 0, len(evs)*eventColumns)
	for i, e := range evs {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteByte('(')
		for c := 0; c < eventColumns; c++ {
			if c > 0 {
				q.WriteByte(',')
			}
			fmt.Fprintf(&q, "$%d", i*eventColumns+c+1)
		}
		q.WriteByte(')')
		args = append(args,
			e.ID, e.Time, e.Project, e.Provider, e.Method, e.Path, e.Model, e.Status,
			e.DurationMS, e.TTFBMS, e.Stream, e.Input, e.Output, e.CacheRead,
			e.CacheWrite, e.UsageKnown, e.CostMicros, e.CostKnown, e.RunID, e.ErrorType,
			e.Aborted, e.Truncated, e.BytesServed)
	}
	q.WriteString(` ON CONFLICT (id) DO NOTHING`)

	if _, err := s.db.ExecContext(ctx, q.String(), args...); err != nil {
		return fmt.Errorf("insert events: %w", err)
	}
	return nil
}

// SpendSince returns each project's total spend in micro-USD from events at or
// after since.
func (s *Store) SpendSince(ctx context.Context, since time.Time) (map[string]int64, error) {
	return s.SpendBetween(ctx, since, time.Now().Add(24*time.Hour))
}

// SpendBetween returns each project's total spend in micro-USD from events
// with from <= time < until. At startup the guard restores spend from before
// this process began (until = start time): events recorded since then are
// already counted in memory, and counting them again would block a project
// too early.
func (s *Store) SpendBetween(ctx context.Context, from, until time.Time) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
        SELECT project, SUM(cost_micros)::bigint
        FROM events
        WHERE time >= $1 AND time < $2 AND cost_micros > 0
        GROUP BY project`, from, until)
	if err != nil {
		return nil, fmt.Errorf("query spend: %w", err)
	}
	defer rows.Close()

	out := map[string]int64{}
	for rows.Next() {
		var project string
		var micros int64
		if err := rows.Scan(&project, &micros); err != nil {
			return nil, fmt.Errorf("query spend: %w", err)
		}
		out[project] = micros
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query spend: %w", err)
	}
	return out, nil
}
