package store

import (
	"context"
	"fmt"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

// Incident is a stored guard incident. It has no prompt content, only names,
// counts and the postmortem text written from them.
type Incident struct {
	ID           int64
	Time         time.Time
	Project      string
	RunKey       string
	Reason       string
	Detail       string
	Postmortem   string
	PostmortemAt *time.Time
}

// InsertIncident saves an incident and returns its id.
func (s *Store) InsertIncident(ctx context.Context, inc Incident) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO incidents (time, project, run_key, reason, detail)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id`,
		inc.Time, inc.Project, inc.RunKey, inc.Reason, inc.Detail).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert incident: %w", err)
	}
	return id, nil
}

// SetPostmortem attaches the written postmortem to an incident.
func (s *Store) SetPostmortem(ctx context.Context, id int64, text string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE incidents SET postmortem = $2, postmortem_at = now() WHERE id = $1`, id, text)
	if err != nil {
		return fmt.Errorf("set postmortem: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set postmortem: incident %d not found", id)
	}
	return nil
}

// GetIncident loads one incident.
func (s *Store) GetIncident(ctx context.Context, id int64) (Incident, error) {
	var inc Incident
	err := s.db.QueryRowContext(ctx, `
		SELECT id, time, project, run_key, reason, detail, postmortem, postmortem_at
		FROM incidents WHERE id = $1`, id).Scan(
		&inc.ID, &inc.Time, &inc.Project, &inc.RunKey, &inc.Reason, &inc.Detail,
		&inc.Postmortem, &inc.PostmortemAt)
	if err != nil {
		return Incident{}, fmt.Errorf("get incident: %w", err)
	}
	return inc, nil
}

// RecentEvents returns up to limit of a project's most recent events at or
// after since, oldest first. When runID is not empty only that run's events
// are returned. A postmortem uses it to see what happened leading up to an
// incident.
func (s *Store) RecentEvents(ctx context.Context, project, runID string, since time.Time, limit int) ([]events.Event, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, time, project, provider, method, path, model, status,
		       duration_ms, ttfb_ms, stream, input_tokens, output_tokens, cache_read_tokens,
		       cache_write_tokens, usage_known, cost_micros, cost_known, run_id, error_type,
		       aborted, truncated, bytes_served
		FROM (
			SELECT * FROM events
			WHERE project = $1 AND time >= $2 AND ($3 = '' OR run_id = $3)
			ORDER BY time DESC
			LIMIT $4
		) latest
		ORDER BY time ASC`, project, since, runID, limit)
	if err != nil {
		return nil, fmt.Errorf("query recent events: %w", err)
	}
	defer rows.Close()

	var out []events.Event
	for rows.Next() {
		var e events.Event
		if err := rows.Scan(&e.ID, &e.Time, &e.Project, &e.Provider, &e.Method, &e.Path, &e.Model, &e.Status,
			&e.DurationMS, &e.TTFBMS, &e.Stream, &e.Input, &e.Output, &e.CacheRead,
			&e.CacheWrite, &e.UsageKnown, &e.CostMicros, &e.CostKnown, &e.RunID, &e.ErrorType,
			&e.Aborted, &e.Truncated, &e.BytesServed); err != nil {
			return nil, fmt.Errorf("query recent events: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query recent events: %w", err)
	}
	return out, nil
}
