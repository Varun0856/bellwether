package store

import (
	"context"
	"fmt"
	"time"
)

// ListIncidents returns the most recent incidents, newest first. An empty
// project means every project.
func (s *Store) ListIncidents(ctx context.Context, project string, limit int) ([]Incident, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, time, project, run_key, reason, detail, postmortem, postmortem_at
		FROM incidents
		WHERE ($1 = '' OR project = $1)
		ORDER BY time DESC, id DESC
		LIMIT $2`, project, limit)
	if err != nil {
		return nil, fmt.Errorf("list incidents: %w", err)
	}
	defer rows.Close()

	var out []Incident
	for rows.Next() {
		var inc Incident
		if err := rows.Scan(&inc.ID, &inc.Time, &inc.Project, &inc.RunKey, &inc.Reason,
			&inc.Detail, &inc.Postmortem, &inc.PostmortemAt); err != nil {
			return nil, fmt.Errorf("list incidents: %w", err)
		}
		out = append(out, inc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list incidents: %w", err)
	}
	return out, nil
}

// UsageDay is one project's activity on one UTC day.
type UsageDay struct {
	Day            string // YYYY-MM-DD, UTC
	Project        string
	Calls          int64
	BlockedCalls   int64 // refused by Bellwether's own guard
	ErrorCalls     int64 // failed upstream (HTTP 400 and above), not counting guard blocks
	InputTokens    int64
	OutputTokens   int64
	CostMicros     int64
	EstimatedCalls int64 // calls priced with the fallback estimate
}

// DailyUsage totals events per project per UTC day from since onwards, newest
// day first. An empty project means every project.
func (s *Store) DailyUsage(ctx context.Context, project string, since time.Time) ([]UsageDay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT to_char(time AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day,
		       project,
		       count(*),
		       count(*) FILTER (WHERE status = 429 AND error_type LIKE 'bellwether\_%'),
		       count(*) FILTER (WHERE status >= 400 AND NOT (status = 429 AND error_type LIKE 'bellwether\_%')),
		       COALESCE(sum(input_tokens), 0)::bigint,
		       COALESCE(sum(output_tokens), 0)::bigint,
		       COALESCE(sum(cost_micros), 0)::bigint,
		       count(*) FILTER (WHERE usage_known AND NOT cost_known)
		FROM events
		WHERE time >= $1 AND ($2 = '' OR project = $2)
		GROUP BY 1, 2
		ORDER BY 1 DESC, 2`, since, project)
	if err != nil {
		return nil, fmt.Errorf("query usage: %w", err)
	}
	defer rows.Close()

	var out []UsageDay
	for rows.Next() {
		var u UsageDay
		if err := rows.Scan(&u.Day, &u.Project, &u.Calls, &u.BlockedCalls, &u.ErrorCalls,
			&u.InputTokens, &u.OutputTokens, &u.CostMicros, &u.EstimatedCalls); err != nil {
			return nil, fmt.Errorf("query usage: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query usage: %w", err)
	}
	return out, nil
}
