-- Physical schema 1. All names are local to one private Core schema.
CREATE TABLE format (schema_version integer NOT NULL, format_version integer NOT NULL);

CREATE TABLE rollouts (id text PRIMARY KEY, seq bigint NOT NULL);
CREATE TABLE sessions (
    id text PRIMARY KEY,
    rollout text NOT NULL REFERENCES rollouts ON DELETE CASCADE,
    version bigint NOT NULL,
    state bytea NOT NULL,
    hashes text[] NOT NULL
);
CREATE INDEX session_rollout ON sessions(rollout);

-- A detached copy keeps its original writer even if that session disappears.
CREATE TABLE entries (
    rollout text NOT NULL REFERENCES rollouts ON DELETE CASCADE,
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
    PRIMARY KEY(rollout,id),
    UNIQUE(rollout,seq)
);
CREATE INDEX entry_parent ON entries(rollout,parent,seq) WHERE projection IS NOT NULL;
CREATE INDEX entry_history ON entries(rollout,seq) WHERE projection IS NOT NULL;
CREATE INDEX entry_kind ON entries(rollout,kind,seq);
CREATE INDEX entry_reference ON entries(rollout,kind,reference,seq);
CREATE INDEX entry_writer ON entries(rollout,writer,seq);

CREATE TABLE receipts (
    session_id text NOT NULL REFERENCES sessions ON DELETE CASCADE,
    id text NOT NULL,
    version bigint NOT NULL,
    digest text NOT NULL,
    first_seq bigint NOT NULL,
    last_seq bigint NOT NULL,
    PRIMARY KEY(session_id,id)
);
CREATE TABLE attempts (
    session_id text NOT NULL REFERENCES sessions ON DELETE CASCADE,
    id text NOT NULL,
    version bigint NOT NULL,
    purpose text NOT NULL,
    payload bytea NOT NULL,
    logical_size bigint NOT NULL,
    hashes text[] NOT NULL,
    links text[] NOT NULL,
    PRIMARY KEY(session_id,id),
    UNIQUE(session_id,version)
);
CREATE INDEX attempt_purpose ON attempts(session_id,purpose,version);
CREATE TABLE inputs (
    session_id text NOT NULL REFERENCES sessions ON DELETE CASCADE,
    id text NOT NULL,
    kind text NOT NULL,
    accepted_at text NOT NULL,
    queue_id text NOT NULL,
    state text NOT NULL,
    entry_id text NOT NULL DEFAULT '',
    PRIMARY KEY(session_id,id)
);
CREATE INDEX input_status ON inputs(session_id,kind,state);
CREATE TABLE pending (
    session_id text NOT NULL REFERENCES sessions ON DELETE CASCADE,
    kind text NOT NULL,
    key text NOT NULL,
    input_kind text NOT NULL,
    owner_id text NOT NULL,
    seq bigint NOT NULL,
    entry_id text NOT NULL,
    PRIMARY KEY(session_id,kind,key)
);
CREATE INDEX pending_seq ON pending(session_id,seq);
CREATE INDEX pending_kind ON pending(session_id,kind,input_kind,seq);
CREATE INDEX pending_owner ON pending(session_id,kind,owner_id);

-- Each persisted hash occurrence in an owner's hashes[] contributes one
-- reference. Entry bodies, projections, attempts and checkpoints share bytes.
CREATE TABLE payloads (
    hash text PRIMARY KEY,
    refs bigint NOT NULL CHECK (refs > 0),
    data bytea NOT NULL CHECK (encode(sha256(data), 'hex') = hash)
);
