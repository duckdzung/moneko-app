package telemetry

import (
	"context"
	"database/sql"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/semconv/v1.37.0"
)

// PoolNameLedger is the fixed pool.name label for the ledger database pool.
const PoolNameLedger = "ledger"

// RecordPoolStats reports database pool usage and waits from sql.DBStats.
// Call it periodically from cmd/moneko-api, for example every 10 seconds:
//
//	go func() {
//		tick := time.NewTicker(10 * time.Second)
//		defer tick.Stop()
//		for {
//			select {
//			case <-ctx.Done():
//				return
//			case <-tick.C:
//				tel.RecordPoolStats(ctx, telemetry.PoolNameLedger, sqlDB.Stats())
//			}
//		}
//	}()
//
// It records absolute gauges for in-use, idle and max connections and converts
// the cumulative wait counters into per-interval deltas. A replaced *sql.DB
// yields zero deltas until its counters catch up; deltas are never negative.
func (t *Telemetry) RecordPoolStats(ctx context.Context, pool string, stats sql.DBStats) {
	name := boundedPool(pool)
	poolAttrs := metric.WithAttributes(semconv.DBClientConnectionPoolName(name))

	t.poolConnections.Record(ctx, int64(max(stats.InUse, 0)), metric.WithAttributes(
		semconv.DBClientConnectionPoolName(name), semconv.DBClientConnectionStateUsed,
	))
	t.poolConnections.Record(ctx, int64(max(stats.Idle, 0)), metric.WithAttributes(
		semconv.DBClientConnectionPoolName(name), semconv.DBClientConnectionStateIdle,
	))
	t.poolMax.Record(ctx, int64(max(stats.MaxOpenConnections, 0)), poolAttrs)

	t.poolMu.Lock()
	last := t.poolLast[name]
	t.poolLast[name] = poolSnapshot{waitCount: stats.WaitCount, waitDuration: stats.WaitDuration}
	t.poolMu.Unlock()

	if d := stats.WaitCount - last.waitCount; d > 0 {
		t.poolWaitCount.Add(ctx, d, poolAttrs)
	}
	if d := stats.WaitDuration - last.waitDuration; d > 0 {
		t.poolWaitTime.Record(ctx, d.Seconds(), poolAttrs)
	}
}
