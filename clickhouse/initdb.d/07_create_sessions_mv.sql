-- Recomputes every session of today and yesterday (UTC) from connections every 5 minutes.
-- Older days are left as they are: late flows for them still land in flows/connections but
-- no longer change sessions.
--
-- Grouping: connections are walked in start order per (source, destination, day), and a
-- connection opens a new session when it starts 5+ minutes after the latest last_event_at
-- of every connection before it. That is the running max, not just the previous row's,
-- so one long download keeps a session open while short connections come and go.
--
-- The second half of the UNION marks every session already stored for those days as
-- deleted, one millisecond after its own version. Sessions recomputed in the first half
-- are written with now64(), which is minutes newer, so they win; sessions that no longer
-- exist stay deleted.
CREATE MATERIALIZED VIEW IF NOT EXISTS sessions_mv
REFRESH EVERY 5 MINUTE APPEND TO sessions_store
AS
SELECT
    tenant_id,
    network_id,
    day,
    src_type,
    src_id,
    dst_type,
    dst_id,
    reinterpretAsUUID(MD5(toString(
        (tenant_id, network_id, src_type, src_id, dst_type, dst_id, session_start)
    )))                                                  AS session_id,
    anyIf(dst_entity_name, dst_entity_name != '')        AS dst_name,
    session_start                                        AS first_event_at,
    -- Qualified so that ClickHouse doesn't resolve the argument to the alias itself.
    max(conns.last_event_at)                             AS last_event_at,
    count()                                              AS connections,
    countIf(ended = 0)                                   AS open_connections,
    sum(bytes_sent)                                      AS bytes_sent,
    sum(bytes_recv)                                      AS bytes_recv,
    groupUniqArray(src_ip)                               AS src_ips,
    groupUniqArray(dst_ip)                               AS dst_ips,
    -- Named like sessions_store's column, so both halves of the UNION have the same type.
    CAST(groupUniqArray((protocol, dst_port))
         AS Array(Tuple(protocol UInt16, dst_port UInt16)))
                                                         AS services,
    groupUniqArrayArray(reported_by)                     AS reported_by,
    now64(3)                                             AS version,
    toUInt8(0)                                           AS is_deleted
FROM
(
    -- Each connection takes the start of the session it belongs to: the latest
    -- session-opening start at or before it. The frame is RANGE, not ROWS, so it takes in
    -- every connection with the same started_at: ties can come out of this sort in a
    -- different order than in the subquery that set is_new_session, and with ROWS a tie
    -- sorted ahead of the one that opens the session would see no opening start and get
    -- the epoch (a session starting 1970-01-01).
    SELECT
        *,
        max(if(is_new_session, started_at, toDateTime64(0, 3))) OVER (
            PARTITION BY tenant_id, network_id, day, src_type, src_id, dst_type, dst_id
            ORDER BY started_at
            RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
        ) AS session_start
    FROM
    (
        SELECT
            *,
            -- The first connection has an empty frame, whose max is the epoch, so it
            -- always opens a session.
            started_at >= max(last_event_at) OVER (
                PARTITION BY tenant_id, network_id, day, src_type, src_id, dst_type, dst_id
                ORDER BY started_at
                ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
            ) + INTERVAL 5 MINUTE AS is_new_session
        FROM
        (
            SELECT
                *,
                toDate(started_at, 'UTC') AS day
            FROM connections_final
            WHERE start_hour >= toDateTime(toDate(now(), 'UTC') - 1, 'UTC')
        )
        WHERE day >= toDate(now(), 'UTC') - 1
    )
) AS conns
GROUP BY tenant_id, network_id, day, src_type, src_id, dst_type, dst_id, session_start

UNION ALL

SELECT
    tenant_id,
    network_id,
    day,
    src_type,
    src_id,
    dst_type,
    dst_id,
    session_id,
    dst_name,
    first_event_at,
    last_event_at,
    connections,
    open_connections,
    bytes_sent,
    bytes_recv,
    src_ips,
    dst_ips,
    services,
    reported_by,
    version + INTERVAL 1 MILLISECOND AS version,
    toUInt8(1)                       AS is_deleted
FROM sessions_store FINAL
WHERE day >= toDate(now(), 'UTC') - 1;
