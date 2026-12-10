CREATE MATERIALIZED VIEW IF NOT EXISTS connections_mv TO connections AS
WITH end_ts > toDateTime64(0, 3) AS is_end
SELECT
    tenant_id,
    network_id,
    toStartOfHour(start_ts)                                                                AS start_hour,
    src_type,
    src_entity_id                                                                          AS src_id,
    src_ip,
    dst_ip,
    src_port,
    dst_port,
    protocol,
    min(start_ts)                                                                          AS started_at,
    max(if(is_end, end_ts, start_ts))                                                      AS last_event_at,
    max(toUInt8(is_end))                                                                   AS ended,
    max(if(is_end, flows.bytes_sent, 0))                                                   AS bytes_sent,
    max(if(is_end, flows.bytes_recv, 0))                                                   AS bytes_recv,
    argMaxState(
        (toString(dst_type), dst_entity_id, dst_entity_name),
        toUInt8(multiIf(dst_type IN ('egress_route', 'node', 'extclient'), 2,
                        dst_entity_id != '', 1,
                        0))
    )                                                                                      AS dst_label,
    CAST(groupUniqArray((host_id, host_name)) AS Array(Tuple(host_id String, host_name String))) AS reported_by
FROM flows
WHERE src_type IN ('user', 'node', 'extclient')
GROUP BY
    tenant_id, network_id, start_hour, src_type, src_id,
    src_ip, dst_ip, src_port, dst_port, protocol;
