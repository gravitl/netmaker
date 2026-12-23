-- Current sessions: the latest version of each, deleted ones dropped.
-- status is 'active' while the last event is less than 5 minutes old, the same gap that
-- ends a session. sessions_mv refreshes every 5 minutes, so it can lag by that much.
-- Filter on tenant_id / network_id / day where possible; they are the table's sort key.
CREATE OR REPLACE VIEW sessions AS
SELECT
    tenant_id,
    network_id,
    day,
    session_id,
    src_type,
    src_id,
    dst_type,
    dst_id,
    dst_name,
    first_event_at,
    last_event_at,
    toUInt64(dateDiff('second', first_event_at, last_event_at))           AS duration_s,
    if(last_event_at > now64(3) - INTERVAL 5 MINUTE, 'active', 'inactive') AS status,
    connections,
    open_connections,
    bytes_sent,
    bytes_recv,
    src_ips,
    dst_ips,
    services,
    reported_by
FROM sessions_store FINAL;
