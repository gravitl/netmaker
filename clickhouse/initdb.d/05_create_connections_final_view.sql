-- The connections table with every connection's partial rows merged into one, plus the
-- destination fields sessions are grouped on. Filters on tenant_id, network_id and
-- start_hour are pushed down into the scan of connections.
--
-- dst_id is what makes two connections go to "the same destination": the destination
-- entity the connection was labelled with, i.e. the highest-priority label any reporting
-- host gave it (egress_route / node / extclient over a named external), so all the IPs
-- behind one egress route or one DNS name are one destination. Only a connection no host
-- could label falls back to its IP.
CREATE OR REPLACE VIEW connections_final AS
SELECT
    *,
    dst_label.1 AS dst_type,
    dst_label.2 AS dst_entity_id,
    dst_label.3 AS dst_entity_name,
    if(dst_label.2 != '', dst_label.2, dst_ip) AS dst_id
FROM
(
    SELECT
        tenant_id,
        network_id,
        start_hour,
        src_type,
        src_id,
        src_ip,
        dst_ip,
        src_port,
        dst_port,
        protocol,
        -- Qualified so that ClickHouse doesn't resolve the argument to the alias itself.
        min(connections.started_at)                  AS started_at,
        max(connections.last_event_at)               AS last_event_at,
        max(connections.ended)                       AS ended,
        max(connections.bytes_sent)                  AS bytes_sent,
        max(connections.bytes_recv)                  AS bytes_recv,
        argMaxMerge(connections.dst_label)           AS dst_label,
        groupUniqArrayArray(connections.reported_by) AS reported_by
    FROM connections
    GROUP BY
        tenant_id, network_id, start_hour, src_type, src_id,
        src_ip, dst_ip, src_port, dst_port, protocol
);
