CREATE TABLE control_plane.agent_runs (
    id text PRIMARY KEY DEFAULT gen_random_uuid()::text,
    conversation_id text NOT NULL REFERENCES control_plane.conversations(id),
    input_id bigint NOT NULL UNIQUE REFERENCES control_plane.messages(id),
    answer_id bigint UNIQUE REFERENCES control_plane.messages(id),
    state text NOT NULL DEFAULT 'pending',
    reason text NOT NULL DEFAULT '',
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 12),
    decision_attempts integer NOT NULL DEFAULT 0 CHECK (decision_attempts BETWEEN 0 AND 3),
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    CHECK ((finished_at IS NOT NULL) = (state IN ('succeeded','failed','cancelled'))),
    CHECK ((answer_id IS NOT NULL) = (state='succeeded'))
);
CREATE UNIQUE INDEX one_active_run ON control_plane.agent_runs(conversation_id)
    WHERE finished_at IS NULL;
CREATE INDEX conversation_history ON control_plane.agent_runs(conversation_id,input_id);

-- Per-Run writers lock the Run row until commit. IDs are cursors, not counts.
CREATE TABLE control_plane.agent_run_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id text NOT NULL REFERENCES control_plane.agent_runs(id) ON DELETE CASCADE,
    payload bytea NOT NULL
);
CREATE INDEX run_events ON control_plane.agent_run_events(run_id,id);
