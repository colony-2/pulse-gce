package pulsegce

import "context"

type LogStats struct {
	Incomplete     bool  `json:"incomplete"`
	Expired        bool  `json:"expired"`
	Finalized      bool  `json:"finalized"`
	WorkerBytes    int64 `json:"worker_bytes"`
	PrunedBytes    int64 `json:"pruned_worker_bytes"`
	EvictedRecords int64 `json:"evicted_records"`
	RetainedBytes  int64 `json:"retained_log_cost_bytes"`
}

func (store *Store) LogStats(ctx context.Context, id string) (LogStats, error) {
	var stats LogStats
	err := store.db.QueryRowContext(ctx, `SELECT incomplete,expired,finalized>0,next_byte,pruned_byte,evicted,stored FROM attempts WHERE id=?`, id).Scan(&stats.Incomplete, &stats.Expired, &stats.Finalized, &stats.WorkerBytes, &stats.PrunedBytes, &stats.EvictedRecords, &stats.RetainedBytes)
	return stats, err
}

type ArchiveStats struct {
	RetainedBytes    int64 `json:"retained_log_cost_bytes"`
	EvictedRecords   int64 `json:"evicted_records"`
	AffectedLaunches int64 `json:"evicted_launches"`
}

func (store *Store) ArchiveStats(ctx context.Context) (ArchiveStats, error) {
	var stats ArchiveStats
	err := store.db.QueryRowContext(ctx, `SELECT coalesce(sum(stored),0),coalesce(sum(evicted),0),coalesce(sum(evicted>0),0) FROM attempts`).Scan(&stats.RetainedBytes, &stats.EvictedRecords, &stats.AffectedLaunches)
	return stats, err
}
