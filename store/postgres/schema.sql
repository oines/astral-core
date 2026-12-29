-- One installation per database. All relationships are namespace-local.
CREATE SCHEMA astral_core;
SET LOCAL search_path = astral_core, pg_temp;

CREATE TABLE format (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    schema_version integer NOT NULL, format_version integer NOT NULL
);

CREATE TABLE rollouts (
    namespace_key bytea NOT NULL,
    id text NOT NULL,
    seq bigint NOT NULL,
    PRIMARY KEY(namespace_key,id)
);
CREATE TABLE sessions (
    namespace_key bytea NOT NULL,
    id text NOT NULL,
    rollout text NOT NULL,
    version bigint NOT NULL,
    state bytea NOT NULL,
    hashes text[] NOT NULL,
    head text NOT NULL,
    config text NOT NULL,
    unresolved boolean NOT NULL,
    approval boolean NOT NULL,
    last_run bytea,
    PRIMARY KEY(namespace_key,id),
    FOREIGN KEY(namespace_key,rollout) REFERENCES rollouts ON DELETE CASCADE
);
CREATE INDEX session_rollout ON sessions(namespace_key,rollout);

-- A detached copy keeps its original writer even if that session disappears.
CREATE TABLE entries (
    namespace_key bytea NOT NULL,
    rollout text NOT NULL,
    id text NOT NULL,
    seq bigint NOT NULL,
    writer text NOT NULL,
    parent text NOT NULL,
    kind text NOT NULL,
    reference text NOT NULL,
    payload bytea NOT NULL,
    projection bytea,
    logical_size bigint NOT NULL,
    hashes text[] NOT NULL,
    links text[] NOT NULL,
    entry_time text,
    selection bytea,
    PRIMARY KEY(namespace_key,rollout,id),
    UNIQUE(namespace_key,rollout,seq),
    FOREIGN KEY(namespace_key,rollout) REFERENCES rollouts ON DELETE CASCADE
);
CREATE INDEX entry_parent ON entries(namespace_key,rollout,parent,seq) WHERE projection IS NOT NULL;
CREATE INDEX entry_kind ON entries(namespace_key,rollout,kind,seq);
CREATE INDEX entry_reference ON entries(namespace_key,rollout,kind,reference,seq) WHERE reference<>'';
CREATE INDEX entry_writer ON entries(namespace_key,rollout,writer,seq);

CREATE TABLE receipts (
    namespace_key bytea NOT NULL,
    session_id text NOT NULL,
    id text NOT NULL,
    version bigint NOT NULL,
    digest text NOT NULL,
    first_seq bigint NOT NULL,
    last_seq bigint NOT NULL,
    PRIMARY KEY(namespace_key,session_id,id),
    FOREIGN KEY(namespace_key,session_id) REFERENCES sessions ON DELETE CASCADE
);
CREATE TABLE attempts (
    namespace_key bytea NOT NULL,
    session_id text NOT NULL,
    id text NOT NULL,
    version bigint NOT NULL,
    purpose text NOT NULL,
    payload bytea NOT NULL,
    logical_size bigint NOT NULL,
    hashes text[] NOT NULL,
    links text[] NOT NULL,
    PRIMARY KEY(namespace_key,session_id,id),
    UNIQUE(namespace_key,session_id,version),
    FOREIGN KEY(namespace_key,session_id) REFERENCES sessions ON DELETE CASCADE
);
CREATE INDEX attempt_purpose ON attempts(namespace_key,session_id,purpose,version);
CREATE TABLE inputs (
    namespace_key bytea NOT NULL,
    session_id text NOT NULL,
    id text NOT NULL,
    kind text NOT NULL,
    accepted_at text NOT NULL,
    queue_id text NOT NULL,
    state text NOT NULL,
    entry_id text NOT NULL DEFAULT '',
    PRIMARY KEY(namespace_key,session_id,id),
    FOREIGN KEY(namespace_key,session_id) REFERENCES sessions ON DELETE CASCADE
);
CREATE INDEX input_status ON inputs(namespace_key,session_id,kind,state);
CREATE TABLE pending (
    namespace_key bytea NOT NULL,
    session_id text NOT NULL,
    kind text NOT NULL,
    key text NOT NULL,
    input_kind text NOT NULL,
    owner_id text NOT NULL,
    seq bigint NOT NULL,
    entry_id text NOT NULL,
    PRIMARY KEY(namespace_key,session_id,kind,key),
    FOREIGN KEY(namespace_key,session_id) REFERENCES sessions ON DELETE CASCADE
);
CREATE INDEX pending_seq ON pending(namespace_key,session_id,seq);
CREATE INDEX pending_kind ON pending(namespace_key,session_id,kind,input_kind,seq);
CREATE INDEX pending_owner ON pending(namespace_key,session_id,kind,owner_id);

-- A body is shared only within its namespace. Each persisted hash occurrence
-- in an owner's hashes[] contributes one reference.
CREATE TABLE payloads (
    namespace_key bytea NOT NULL,
    hash text NOT NULL,
    refs bigint NOT NULL CHECK (refs > 0),
    data bytea NOT NULL CHECK (encode(sha256(data), 'hex') = hash),
    PRIMARY KEY(namespace_key,hash)
);

-- Missing and reset settings both deny access. The transaction binds a
-- trusted digest, never a raw name. Runtime credentials must not bypass RLS.
DO $$
DECLARE
    tbl text;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['rollouts','sessions','entries','receipts','attempts','inputs','pending','payloads']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', tbl);
        -- With no separate WITH CHECK, USING also constrains writes.
        EXECUTE format($policy$
            CREATE POLICY bound_namespace ON %I
            USING (namespace_key = (SELECT decode(nullif(current_setting('astral.namespace_key',true),''),'hex')))
        $policy$, tbl);
    END LOOP;
END $$;
