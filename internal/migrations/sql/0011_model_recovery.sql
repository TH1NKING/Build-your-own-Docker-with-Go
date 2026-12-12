-- A model decision can finish while the original Worker is unreachable.
-- Keep the complete response private until the same Sandbox recovers.
ALTER TABLE control_plane.agent_runs
    ADD COLUMN resume_state text CHECK (resume_state IN ('pending','model')),
    ADD COLUMN deferred_decision bytea,
    ADD CHECK (resume_state IS NULL OR state='recovering'),
    ADD CHECK (deferred_decision IS NULL OR resume_state IS NOT DISTINCT FROM 'model');

-- The sweep materializes deadlines. Readers and transitions must already
-- see the effective state between sweeps, including a queued continuation.
CREATE VIEW control_plane.execution_status AS
    SELECT e.*, CASE
        WHEN state IN ('leased','recovering') AND recovery_until<=clock_timestamp() THEN 'worker_lost'
        WHEN state='leased' AND lease_expires_at<=clock_timestamp() THEN 'recovering'
        ELSE state END AS effective_state
    FROM control_plane.executions e;

CREATE OR REPLACE VIEW control_plane.run_executions AS
    SELECT e.id,e.result,CASE
        WHEN e.effective_state='queued' AND p.effective_state IN ('recovering','worker_lost') THEN p.effective_state
        WHEN e.effective_state='queued' THEN 'waiting'
        WHEN e.effective_state='leased' AND e.result IS NOT NULL THEN 'completed'
        WHEN e.effective_state='leased' THEN 'executing'
        ELSE e.effective_state END AS progress
    FROM control_plane.execution_status e
    LEFT JOIN control_plane.execution_status p ON p.id=e.previous_id;
