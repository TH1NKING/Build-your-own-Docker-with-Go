ALTER TABLE control_plane.agent_runs
    ADD COLUMN budget_ns bigint NOT NULL DEFAULT 600000000000 CHECK (budget_ns > 0),
    ADD COLUMN execution_ns bigint NOT NULL DEFAULT 0 CHECK (execution_ns BETWEEN 0 AND budget_ns);
