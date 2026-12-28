BEGIN;

-- Set when a requester reply lands during a run. That run's result is rejected
-- and the investigation repeats with the complete conversation.
ALTER TABLE investigations ADD COLUMN reply_pending boolean NOT NULL DEFAULT false;

-- Row triggers do not fire for TRUNCATE, so the append-only tables need both.
CREATE TRIGGER audit_events_no_truncate BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION reject_audit_mutation();
CREATE TRIGGER case_messages_no_truncate BEFORE TRUNCATE ON case_messages
    FOR EACH STATEMENT EXECUTE FUNCTION reject_audit_mutation();

-- definition is a snapshot: editing the configuration never changes an open run.
CREATE TABLE workflow_runs (
    id text PRIMARY KEY,
    case_id text NOT NULL REFERENCES investigations(id),
    ticket_id text NOT NULL REFERENCES tickets(id),
    workflow text NOT NULL,
    definition jsonb NOT NULL CHECK (jsonb_typeof(definition) = 'object'),
    group_key text NOT NULL DEFAULT '',
    status text NOT NULL CHECK (status IN ('RUNNING', 'COMPLETED', 'STOPPED', 'CANCELLED')),
    created_at timestamptz NOT NULL,
    completed_at timestamptz,
    CHECK ((status = 'RUNNING') = (completed_at IS NULL))
);
CREATE UNIQUE INDEX workflow_runs_one_open_per_ticket ON workflow_runs(ticket_id) WHERE status = 'RUNNING';
CREATE UNIQUE INDEX workflow_runs_one_open_per_group ON workflow_runs(workflow, group_key)
    WHERE status = 'RUNNING' AND group_key <> '';
CREATE INDEX workflow_runs_newest ON workflow_runs(created_at DESC, id DESC);

CREATE TABLE workflow_steps (
    run_id text NOT NULL REFERENCES workflow_runs(id),
    position integer NOT NULL CHECK (position >= 0),
    step_id text NOT NULL,
    status text NOT NULL CHECK (status IN ('PENDING', 'ACTIVE', 'NEEDS_DECISION', 'COMPLETED', 'STOPPED', 'SKIPPED')),
    investigation_id text UNIQUE REFERENCES investigations(id),
    started_at timestamptz,
    due_at timestamptz,
    completed_at timestamptz,
    actor text NOT NULL DEFAULT '',
    proof text NOT NULL DEFAULT '' CHECK (proof IN ('', 'wardstone', 'person', 'tool')),
    outcome text NOT NULL DEFAULT '',
    note text NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, position),
    UNIQUE (run_id, step_id),
    CHECK (status <> 'COMPLETED' OR proof <> '')
);
CREATE UNIQUE INDEX workflow_steps_one_current ON workflow_steps(run_id) WHERE status IN ('ACTIVE', 'NEEDS_DECISION');

-- Duplicate tickets that joined an open run instead of starting their own.
CREATE TABLE workflow_members (
    investigation_id text PRIMARY KEY REFERENCES investigations(id),
    run_id text NOT NULL REFERENCES workflow_runs(id),
    joined_at timestamptz NOT NULL
);
CREATE INDEX workflow_members_run ON workflow_members(run_id, joined_at);

CREATE FUNCTION protect_workflow_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'workflow history cannot be deleted';
    END IF;
    IF OLD.status IN ('COMPLETED', 'STOPPED', 'CANCELLED', 'SKIPPED') THEN
        RAISE EXCEPTION 'finished workflow records are immutable';
    END IF;
    IF TG_TABLE_NAME = 'workflow_runs' THEN
        IF (to_jsonb(NEW) - 'status' - 'completed_at') IS DISTINCT FROM (to_jsonb(OLD) - 'status' - 'completed_at') THEN
            RAISE EXCEPTION 'workflow run definition is immutable';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER workflow_runs_protect BEFORE UPDATE OR DELETE ON workflow_runs
    FOR EACH ROW EXECUTE FUNCTION protect_workflow_history();
CREATE TRIGGER workflow_steps_protect BEFORE UPDATE OR DELETE ON workflow_steps
    FOR EACH ROW EXECUTE FUNCTION protect_workflow_history();
CREATE TRIGGER workflow_members_protect BEFORE UPDATE OR DELETE ON workflow_members
    FOR EACH ROW EXECUTE FUNCTION reject_audit_mutation();

INSERT INTO schema_migrations(version) VALUES (13);

COMMIT;
