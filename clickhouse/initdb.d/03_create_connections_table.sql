CREATE TABLE IF NOT EXISTS connections (
    -- Connection key (identical across hosts and START/DESTROY events)
    tenant_id          LowCardinality(String),
    network_id         LowCardinality(String),
    start_hour         DateTime,
    src_type           LowCardinality(String),
    src_id             String,
    src_ip             String,
    dst_ip             String,
    src_port           UInt16,
    dst_port           UInt16,
    protocol           UInt16,

    -- Merged values
    started_at         SimpleAggregateFunction(min, DateTime64(3)),
    last_event_at      SimpleAggregateFunction(max, DateTime64(3)),
    ended              SimpleAggregateFunction(max, UInt8),

    -- From the source's point of view: sent = upload, recv = download.
    -- Unlike flows, where they are relative to the reporting host.
    bytes_sent         SimpleAggregateFunction(max, UInt64),
    bytes_recv         SimpleAggregateFunction(max, UInt64),

    -- Best destination label across reporting hosts: (dst_type, dst_entity_id, dst_entity_name),
    -- preferring egress_route/node/extclient over a named external over a bare IP.
    dst_label          AggregateFunction(argMax, Tuple(String, String, String), UInt8),

    -- Hosts that reported this connection (the path)
    reported_by        SimpleAggregateFunction(groupUniqArrayArray, Array(Tuple(host_id String, host_name String)))
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMMDD(start_hour)
ORDER BY (tenant_id, network_id, start_hour, src_type, src_id, src_ip, dst_ip, dst_port, protocol, src_port);
