CREATE TABLE events (
    id                 text        PRIMARY KEY,
    time               timestamptz NOT NULL,
    project            text        NOT NULL,
    provider           text        NOT NULL,
    method             text        NOT NULL,
    path               text        NOT NULL,
    model              text        NOT NULL DEFAULT '',
    status             integer     NOT NULL,
    duration_ms        bigint      NOT NULL DEFAULT 0,
    ttfb_ms            bigint      NOT NULL DEFAULT 0,
    stream             boolean     NOT NULL DEFAULT false,
    input_tokens       bigint      NOT NULL DEFAULT 0,
    output_tokens      bigint      NOT NULL DEFAULT 0,
    cache_read_tokens  bigint      NOT NULL DEFAULT 0,
    cache_write_tokens bigint      NOT NULL DEFAULT 0,
    usage_known        boolean     NOT NULL DEFAULT false,
    cost_micros        bigint      NOT NULL DEFAULT 0,
    cost_known         boolean     NOT NULL DEFAULT false,
    run_id             text        NOT NULL DEFAULT '',
    error_type         text        NOT NULL DEFAULT '',
    aborted            boolean     NOT NULL DEFAULT false,
    truncated          boolean     NOT NULL DEFAULT false,
    bytes_served       bigint      NOT NULL DEFAULT 0
);

-- "What did this project spend since midnight?" and the dashboard's
-- per-project timelines both filter on project and time.
CREATE INDEX events_project_time_idx ON events (project, time DESC);

-- Fetching every call of one agent run, for postmortems.
CREATE INDEX events_run_idx ON events (project, run_id, time)
    WHERE run_id <> '';
