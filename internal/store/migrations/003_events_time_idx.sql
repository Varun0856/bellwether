-- Retention deletes the oldest events across all projects, which the
-- (project, time) index cannot serve.
CREATE INDEX events_time_idx ON events (time);
