-- The call tracer's call detail records (docs/cdr.md): one row per call, keyed by its trace ID. The tracer applies
-- this before its first write (-cdr-postgres-migrate) and records it in cdr_migrations; a DBA can apply it by hand
-- instead.
-- record holds the whole record as docs/cdr.schema.json gives it; the columns beside it are the ones worth an index
-- or a quick filter.
CREATE TABLE IF NOT EXISTS cdr (
    trace_id        text        PRIMARY KEY,
    schema_version  integer     NOT NULL,
    conversation_id text,
    start_time      timestamptz NOT NULL,
    end_time        timestamptz NOT NULL,
    caller          text        NOT NULL,
    callee          text        NOT NULL,
    peer            text,
    outcome         text        NOT NULL,
    sip_status      integer,
    complete        boolean     NOT NULL,
    record          jsonb       NOT NULL,
    written_at      timestamptz NOT NULL DEFAULT now()
);

-- A backend looks its calls up by its own id.
CREATE INDEX IF NOT EXISTS cdr_conversation_id ON cdr (conversation_id) WHERE conversation_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS cdr_start_time ON cdr (start_time);
