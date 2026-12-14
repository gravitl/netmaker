-- Sessions: activity from one source to one destination with no gap of 5 minutes or more,
-- split at midnight UTC. Written by sessions_mv; read through the sessions view, which
-- applies FINAL so only each session's latest version is visible.
--
-- sessions_mv rewrites today's and yesterday's sessions on every refresh. A session whose
-- id is no longer produced (its start moved, or it was joined into an earlier session)
-- gets a row with is_deleted = 1, which FINAL drops.
CREATE TABLE IF NOT EXISTS sessions_store (
    tenant_id          LowCardinality(String),
    network_id         LowCardinality(String),
    day                Date,
    src_type           LowCardinality(String),
    src_id             String,
    dst_type           LowCardinality(String),
    dst_id             String,

    -- MD5 of the key above plus first_event_at, so it is stable across refreshes.
    session_id         UUID,

    dst_name           String,
    -- Start of the session's first connection, and the latest event of any of its
    -- connections (a connection's end, or its start while it is still open).
    first_event_at     DateTime64(3),
    last_event_at      DateTime64(3),
    connections        UInt64,
    open_connections   UInt64,

    -- From the source's point of view: sent = upload, recv = download.
    bytes_sent         UInt64,
    bytes_recv         UInt64,

    src_ips            Array(String),
    dst_ips            Array(String),
    services           Array(Tuple(protocol UInt16, dst_port UInt16)),
    reported_by        Array(Tuple(host_id String, host_name String)),

    version            DateTime64(3),
    is_deleted         UInt8
)
ENGINE = ReplacingMergeTree(version, is_deleted)
PARTITION BY toYYYYMMDD(day)
ORDER BY (tenant_id, network_id, day, src_type, src_id, dst_type, dst_id, session_id);
