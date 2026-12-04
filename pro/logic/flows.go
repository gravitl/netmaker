package logic

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	ch "github.com/gravitl/netmaker/clickhouse"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/servercfg"
)

const (
	flowsCleanupHookID       = "flows-cleanup-loop"
	flowsCleanupHookInterval = 24 * time.Hour
)

func StartFlowCleanupLoop() {
	logic.HookManagerCh <- models.HookDetails{
		ID:       flowsCleanupHookID,
		Hook:     logic.WrapHook(CleanupFlows),
		Interval: flowsCleanupHookInterval,
	}
}

func StopFlowCleanupLoop() {
	logic.StopHook(flowsCleanupHookID)
}

// flowTables are the clickhouse tables holding flow data, each partitioned by day
// (toYYYYMMDD), whose partitions past the retention period CleanupFlows drops.
var flowTables = []string{"flows", "connections", "sessions_store"}

func CleanupFlows() error {
	ctx := ch.WithContext(context.Background())

	retentionPeriod := logic.GetAuditLogsRetentionPeriodInDays(db.WithContext(context.Background()))
	if retentionPeriod <= 0 {
		retentionPeriod = 7
	}

	conn, err := ch.FromContext(ctx)
	if err != nil {
		return fmt.Errorf("clickhouse connection not available: %w", err)
	}

	cutoff := time.Now().AddDate(0, 0, -1*retentionPeriod)

	var cleanErr error
	for _, table := range flowTables {
		cleanErr = errors.Join(cleanErr, dropPartitionsBefore(ctx, conn, table, cutoff))
	}
	return cleanErr
}

func dropPartitionsBefore(ctx context.Context, conn clickhouse.Conn, table string, cutoff time.Time) error {
	rows, err := conn.Query(ctx, `
SELECT DISTINCT parts.partition
FROM system.parts
WHERE parts.database = {database:String} AND parts.table = {table:String}
ORDER BY parts.partition ASC
`, clickhouse.Named("database", servercfg.GetClickHouseDB()), clickhouse.Named("table", table))
	if err != nil {
		return err
	}
	defer rows.Close()

	var cleanErr error
	for rows.Next() {
		var partitionID string
		err = rows.Scan(&partitionID)
		if err != nil {
			cleanErr = errors.Join(cleanErr, err)
			continue
		}

		partition, err := time.Parse("20060102", partitionID)
		if err != nil {
			cleanErr = errors.Join(cleanErr, err)
			continue
		}

		if partition.Before(cutoff) {
			err = conn.Exec(
				ctx,
				"ALTER TABLE {database:Identifier}.{table:Identifier} DROP partition {partitionID:String}",
				clickhouse.Named("database", servercfg.GetClickHouseDB()),
				clickhouse.Named("table", table),
				clickhouse.Named("partitionID", partitionID),
			)
			if err != nil {
				cleanErr = errors.Join(cleanErr, err)
				continue
			}
		}
	}
	return cleanErr
}
