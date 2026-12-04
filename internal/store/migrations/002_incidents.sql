-- One row per incident the guard raised: a budget crossed, or a run paused for
-- looping. The postmortem is written afterwards and stays empty until then.
CREATE TABLE incidents (
    id            bigserial   PRIMARY KEY,
    time          timestamptz NOT NULL,
    project       text        NOT NULL,
    run_key       text        NOT NULL,   -- "project" or "project/run-id"
    reason        text        NOT NULL,   -- budget_exceeded | loop_detected
    detail        text        NOT NULL DEFAULT '',
    postmortem    text        NOT NULL DEFAULT '',
    postmortem_at timestamptz
);

CREATE INDEX incidents_project_time_idx ON incidents (project, time DESC);
