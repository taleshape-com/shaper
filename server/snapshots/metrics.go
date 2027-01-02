// SPDX-License-Identifier: MPL-2.0

package snapshots

import (
	"context"
	"shaper/server/metrics"
	"time"
)

func recordSnapshotMetrics(ctx context.Context, success bool, totalDuration time.Duration) {
	metrics.RecordSnapshot(ctx, success, totalDuration)
}

func recordSQLiteSnapshotDuration(ctx context.Context, duration time.Duration) {
	metrics.RecordSnapshotSQLiteDuration(ctx, duration)
}

func recordDuckDBSnapshotDuration(ctx context.Context, duration time.Duration) {
	metrics.RecordSnapshotDuckDBDuration(ctx, duration)
}
