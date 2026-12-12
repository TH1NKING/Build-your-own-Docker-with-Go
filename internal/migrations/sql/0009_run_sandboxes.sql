-- A Run has one initial queue entry and a linear chain of continuations.
-- Only the initial entry is eligible for a normal claim.
ALTER TABLE control_plane.executions
    DROP CONSTRAINT executions_agent_run_id_key,
    ADD COLUMN previous_id text UNIQUE REFERENCES control_plane.executions(id),
    DROP CONSTRAINT executions_state_check,
    DROP CONSTRAINT executions_owned_state,
    ADD CONSTRAINT executions_state_check CHECK (state IN ('queued','leased','recovering','worker_lost','completed','cancelled')),
    ADD CONSTRAINT executions_owned_state CHECK (
        (state IN ('queued','cancelled') AND worker_id IS NULL AND generation=0 AND lease_expires_at IS NULL AND result IS NULL)
        OR (state <> 'queued' AND worker_id IS NOT NULL AND generation>0 AND lease_expires_at IS NOT NULL
            AND (state <> 'completed' OR result IS NOT NULL)));
CREATE UNIQUE INDEX initial_execution ON control_plane.executions(agent_run_id) WHERE previous_id IS NULL;
CREATE UNIQUE INDEX one_run_slot ON control_plane.executions(agent_run_id)
    WHERE worker_id IS NOT NULL AND NOT capacity_released;

-- A finished Workload can still hold the Run's Sandbox lease while the model
-- decides what to do. Loss of the preceding reservation also ends a queued step.
CREATE VIEW control_plane.run_executions AS
    SELECT e.id,e.result,CASE
        WHEN e.state='queued' AND p.state IN ('recovering','worker_lost') THEN p.state
        WHEN e.state='queued' THEN 'waiting'
        WHEN e.state='leased' AND e.result IS NOT NULL THEN 'completed'
        WHEN e.state='leased' THEN 'executing'
        ELSE e.state END AS progress
    FROM control_plane.executions e
    LEFT JOIN control_plane.executions p ON p.id=e.previous_id;
