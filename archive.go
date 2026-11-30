package pulsegce

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

var launchIDPattern = regexpLaunchID()

func newRecordReader(data []byte) (*gzip.Reader, error) { return gzip.NewReader(bytes.NewReader(data)) }

const recordOverhead int64 = 64

type GuestRecord struct {
	Sequence     uint64    `json:"sequence"`
	Timestamp    time.Time `json:"timestamp"`
	Kind         string    `json:"kind"`
	Data         []byte    `json:"data,omitempty"`
	ExitCode     *int      `json:"exit_code,omitempty"`
	Signal       int       `json:"signal,omitempty"`
	DroppedBytes int64     `json:"dropped_bytes,omitempty"`
}

func (store *Store) appendGuest(ctx context.Context, id string, record GuestRecord) error {
	if record.Kind != "exit" && record.Signal != 0 || record.Sequence == 0 || record.Sequence >= 1<<63 || len(record.Data) > api.MaxLogRecordBytes || record.Timestamp.IsZero() || record.DroppedBytes < 0 || record.DroppedBytes > 1<<40 {
		return errSequence
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	attempt, err := readAttempt(ctx, tx, id)
	if err != nil {
		return err
	}
	var guestSeq uint64
	var guestDigest []byte
	var finalized int64
	if err := tx.QueryRowContext(ctx, `SELECT guest_seq,guest_digest,finalized FROM attempts WHERE id=?`, id).Scan(&guestSeq, &guestDigest, &finalized); err != nil {
		return err
	}
	if record.Sequence == guestSeq && bytes.Equal(guestDigest, digest[:]) {
		return nil
	}
	if record.Sequence != guestSeq+1 {
		return errSequence
	}
	if attempt.RedeemedAt.IsZero() || finalized != 0 {
		return errTerminal
	}
	started := !attempt.StartedAt.IsZero()
	var source api.LogSource
	var data []byte
	var dropped int64
	switch record.Kind {
	case "start":
		if started || len(record.Data) != 0 || record.ExitCode != nil || record.DroppedBytes != 0 {
			return errSequence
		}
		attempt.StartedAt = record.Timestamp
		attempt.Status = "running"
		source = api.LogSourceLaunch
		data = []byte("started " + attempt.Image.Base)
	case "stdout", "stderr":
		if !started || len(record.Data) == 0 || record.ExitCode != nil || record.DroppedBytes != 0 {
			return errSequence
		}
		source = api.LogSource(record.Kind)
		data = record.Data
	case "gap":
		if !started || len(record.Data) != 0 || record.ExitCode != nil {
			return errSequence
		}
		dropped = record.DroppedBytes
	case "exit":
		if !started || len(record.Data) != 0 || (record.ExitCode == nil) == (record.Signal == 0) || record.ExitCode != nil && (*record.ExitCode < 0 || *record.ExitCode > 255) || record.Signal < 0 || record.Signal > 64 || record.DroppedBytes != 0 {
			return errSequence
		}
		attempt.ExitCode = record.ExitCode
		attempt.ExitSignal = record.Signal
		attempt.Status = "exited"
		attempt.CompletedAt = store.now().UTC()
		source = api.LogSourceLaunch
		if record.ExitCode != nil {
			data = fmt.Appendf(nil, "exited %d", *record.ExitCode)
		} else {
			data = fmt.Appendf(nil, "terminated by signal %d; process exit code unknown", record.Signal)
		}
	case "failed":
		if started || len(record.Data) != 0 || record.ExitCode != nil || record.DroppedBytes != 0 {
			return errSequence
		}
		attempt.Status = "interrupted"
		attempt.CompletedAt = store.now().UTC()
		attempt.Cause = "bootstrap_failed"
		source = api.LogSourceLaunch
		data = []byte("interrupted; process exit unknown; start failed")
	default:
		return errSequence
	}
	if source == api.LogSourceStdout || source == api.LogSourceStderr {
		cost := int64(len(data)) + recordOverhead
		if err := store.evict(ctx, tx, store.now(), cost); err != nil {
			return err
		}
		var stored int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(stored),0) FROM attempts`).Scan(&stored); err != nil {
			return err
		}
		if cost > store.logBytes-stored {
			dropped = int64(len(data))
			source = ""
		}
	}
	if dropped > 0 || record.Kind == "gap" {
		var pending int64
		if err := tx.QueryRowContext(ctx, `SELECT dropped FROM attempts WHERE id=?`, id).Scan(&pending); err != nil {
			return err
		}
		if pending == 0 {
			if err := store.append(ctx, tx, id, record.Timestamp, api.LogSourceLaunch, []byte("capture gap; worker bytes lost"), 0); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET incomplete=1,dropped=dropped+?,next_byte=next_byte+? WHERE id=?`, dropped, dropped, id); err != nil {
			return err
		}
	} else if source != "" {
		if err := store.append(ctx, tx, id, record.Timestamp, source, data, 0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET dropped=0 WHERE id=?`, id); err != nil {
			return err
		}
	}
	if !attempt.CompletedAt.IsZero() {
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET finalized=?,incomplete=max(incomplete,?) WHERE id=?`, store.now().UnixNano(), record.Kind == "failed", id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET guest_seq=?,guest_digest=? WHERE id=?`, record.Sequence, digest[:], id); err != nil {
		return err
	}
	if err := writeAttempt(ctx, tx, attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func (store *Store) append(ctx context.Context, tx *sql.Tx, id string, stamp time.Time, source api.LogSource, data []byte, unused int) error {
	var sequence, offset int64
	if err := tx.QueryRowContext(ctx, `SELECT next_seq,next_byte FROM attempts WHERE id=?`, id).Scan(&sequence, &offset); err != nil {
		return err
	}
	var workerBytes int64
	if source != api.LogSourceLaunch {
		workerBytes = int64(len(data))
	}
	payload := data
	compressed := false
	if store.compress && len(data) >= 128 {
		var buffer bytes.Buffer
		writer := gzip.NewWriter(&buffer)
		if _, err := writer.Write(data); err != nil {
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
		if buffer.Len() < len(data) {
			payload = buffer.Bytes()
			compressed = true
		}
	}
	cost := int64(len(data)) + recordOverhead
	if _, err := tx.ExecContext(ctx, `INSERT INTO records VALUES (?,?,?,?,?,?,?,?,?)`, id, sequence, stamp.UnixNano(), source, payload, len(data), cost, offset, compressed); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE attempts SET next_seq=next_seq+1,next_byte=next_byte+?,stored=stored+? WHERE id=?`, workerBytes, cost, id)
	return err
}

func (store *Store) interrupt(ctx context.Context, id, cause string, definitelyAbsent bool) error {
	return store.interruptAttempt(ctx, id, cause, definitelyAbsent, false)
}

func (store *Store) interruptAttempt(ctx context.Context, id, cause string, definitelyAbsent, unadmittedOnly bool) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	attempt, err := readAttempt(ctx, tx, id)
	if err != nil {
		return err
	}
	if unadmittedOnly && (!attempt.AdmittedAt.IsZero() || !attempt.RedeemedAt.IsZero()) {
		return errTerminal
	}
	now := store.now().UTC()
	if attempt.CompletedAt.IsZero() {
		attempt.Status = "interrupted"
		attempt.Cause = cause
		attempt.CompletedAt = now
		if err := store.append(ctx, tx, id, now, api.LogSourceLaunch, []byte("interrupted; process exit unknown; cause "+cause), 0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET finalized=?,incomplete=1 WHERE id=?`, now.UnixNano(), id); err != nil {
			return err
		}
	}
	if definitelyAbsent {
		attempt.CleanedAt = now
		attempt.CleanupIssue = ""
	}
	if err := writeAttempt(ctx, tx, attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func (store *Store) Sweep(ctx context.Context) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.evict(ctx, tx, store.now(), 0); err != nil {
		return err
	}
	return tx.Commit()
}

func (store *Store) evict(ctx context.Context, tx *sql.Tx, now time.Time, extra int64) error {
	cutoff := now.Add(-store.logAge).UnixNano()
	if _, err := tx.ExecContext(ctx, `DELETE FROM records WHERE id IN (SELECT id FROM attempts WHERE finalized>0 AND finalized<=? AND expired=0)`, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET expired=1,incomplete=1,evicted=evicted+1,stored=0,pruned_byte=next_byte WHERE finalized>0 AND finalized<=? AND expired=0`, cutoff); err != nil {
		return err
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(stored),0) FROM attempts`).Scan(&used); err != nil {
		return err
	}
	for used+extra > store.logBytes {
		var id string
		var seq, offset, size, cost int64
		var source api.LogSource
		err := tx.QueryRowContext(ctx, `SELECT records.id,seq,worker_start,size,cost,source FROM attempts JOIN records ON attempts.id=records.id WHERE finalized>0 ORDER BY finalized,created,records.id,seq LIMIT 1`).Scan(&id, &seq, &offset, &size, &cost, &source)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if source != api.LogSourceLaunch {
			offset += size
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM records WHERE id=? AND seq=?`, id, seq); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET stored=stored-?,incomplete=1,evicted=evicted+1,pruned_byte=max(pruned_byte,?),expired=(stored=?) WHERE id=?`, cost, offset, cost, id); err != nil {
			return err
		}
		used -= cost
	}
	return nil
}

type LogEntry struct {
	api.LaunchLogRecord
	WorkerOffset int64 `json:"worker_offset"`
}

func (store *Store) LogPage(ctx context.Context, request api.LaunchLogRequest) (api.LaunchLogResponse, []LogEntry, int64, error) {
	var response api.LaunchLogResponse
	if !launchIDPattern.MatchString(request.LaunchID) || request.PageSize < 0 || request.PageSize > 100 || len(request.PageToken) > 16384 {
		return response, nil, 0, api.ErrLaunchLogInvalidRequest
	}
	size := request.PageSize
	if size == 0 {
		size = 100
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return response, nil, 0, err
	}
	defer tx.Rollback()
	var first, next uint64
	var expired bool
	var finalized, pruned int64
	id := request.LaunchID
	err = tx.QueryRowContext(ctx, `SELECT next_seq,coalesce((SELECT min(seq) FROM records WHERE id=?),next_seq),expired,finalized,incomplete,pruned_byte FROM attempts WHERE id=?`, id, id).Scan(&next, &first, &expired, &finalized, &response.Incomplete, &pruned)
	if errors.Is(err, sql.ErrNoRows) || expired {
		return api.LaunchLogResponse{}, nil, pruned, api.ErrLaunchLogNotFound
	}
	if err != nil {
		return api.LaunchLogResponse{}, nil, 0, err
	}
	seq := first
	if request.PageToken != "" {
		seq, err = parseToken(store.cursorScope(id), id, request.PageToken)
		if err != nil || seq < first || seq > next {
			return api.LaunchLogResponse{}, nil, pruned, api.ErrLaunchLogCursor
		}
	}
	var sum int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(size),0) FROM records WHERE id=?`, id).Scan(&sum); err != nil {
		return api.LaunchLogResponse{}, nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,timestamp,source,data,worker_start,size,compressed FROM records WHERE id=? AND seq>=? ORDER BY seq LIMIT ?`, id, seq, size)
	if err != nil {
		return api.LaunchLogResponse{}, nil, 0, err
	}
	defer rows.Close()
	response.Records = []api.LaunchLogRecord{}
	entries := []LogEntry{}
	for rows.Next() {
		record, offset, err := scanRecord(rows)
		if err != nil {
			return api.LaunchLogResponse{}, nil, 0, err
		}
		response.Records = append(response.Records, record)
		entries = append(entries, LogEntry{record, offset})
		seq = record.Sequence + 1
	}
	if err := rows.Err(); err != nil {
		return api.LaunchLogResponse{}, nil, 0, err
	}
	response.NextPageToken = token(store.cursorScope(id), id, seq)
	response.HasMore = seq < next
	response.Finalized = finalized != 0
	response.EstimatedTotalSizeBytes = &sum
	return response, entries, pruned, nil
}
