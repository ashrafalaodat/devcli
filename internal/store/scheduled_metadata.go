package store

import (
	"context"

	"devctl.local/devctl/internal/model"
)

// Current windows hold placement even while their activation is blocked. Future
// windows expose a handover deadline without preventing use before that time.
func (t *Tx) clusterSchedule(ctx context.Context, cluster *model.Cluster) error {
	return t.QueryRow(ctx, `SELECT
 min(starts_at) FILTER(WHERE starts_at>clock_timestamp()),
 max(ends_at) FILTER(WHERE starts_at<=clock_timestamp() AND ends_at>clock_timestamp())
 FROM scheduled_bookings WHERE cluster_id=$1 AND state IN ('SCHEDULED','BLOCKED','ACTIVE')`, cluster.ID).Scan(&cluster.NextScheduledAt, &cluster.ScheduledUntil)
}

func (t *Tx) validateInheritedScheduledLimits(ctx context.Context, limit int) error {
	rows, err := t.Query(ctx, "SELECT owner_id FROM developers WHERE max_bookings_override IS NULL ORDER BY owner_id")
	if err != nil {
		return err
	}
	owners := []string{}
	for rows.Next() {
		var owner string
		if err = rows.Scan(&owner); err != nil {
			rows.Close()
			return err
		}
		owners = append(owners, owner)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, owner := range owners {
		if err = t.validateScheduledLimit(ctx, owner, limit); err != nil {
			return err
		}
	}
	return nil
}
