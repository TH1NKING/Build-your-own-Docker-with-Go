ALTER TABLE control_plane.agent_runs
    ADD COLUMN tool_calls integer NOT NULL DEFAULT 0 CHECK (tool_calls BETWEEN 0 AND 8),
    ADD COLUMN execution_id text REFERENCES control_plane.executions(id);

CREATE TABLE control_plane.agent_steps (
    run_id text NOT NULL REFERENCES control_plane.agent_runs(id),
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 1 AND 8),
    execution_id text NOT NULL UNIQUE REFERENCES control_plane.executions(id),
    decision bytea NOT NULL,
    tool_result bytea,
    PRIMARY KEY (run_id,ordinal)
);
CREATE INDEX active_runs ON control_plane.agent_runs(next_attempt_at) WHERE finished_at IS NULL;
