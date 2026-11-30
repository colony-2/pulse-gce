package pulsegce

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	api "github.com/colony-2/pulse-provider-api"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

const DefaultLogAge = 72 * time.Hour
const DefaultLogBytes int64 = 1 << 30

var errSequence = errors.New("unexpected guest record sequence")
var errTerminal = errors.New("launch no longer permits guest operations")

type StoreOptions struct {
	LogAge           time.Duration
	LogBytes         *int64
	Compress         *bool
	ReadOnly         bool
	JournalDirectory string
	Now              func() time.Time
}

type Store struct {
	directory string
	db        *sql.DB
	logAge    time.Duration
	logBytes  int64
	compress  bool
	now       func() time.Time
}

func OpenStore(directory string, options StoreOptions) (*Store, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if !options.ReadOnly {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state directory must be private and not a symlink")
	}
	journal := directory
	if options.JournalDirectory != "" {
		journal, err = filepath.Abs(options.JournalDirectory)
		if err != nil {
			return nil, err
		}
		if !options.ReadOnly {
			if err := os.MkdirAll(journal, 0700); err != nil {
				return nil, err
			}
		}
		info, err := os.Lstat(journal)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("log directory must be private and not a symlink")
		}
	}
	dbPath := filepath.Join(journal, "owner.sqlite")
	if !options.ReadOnly {
		file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
	}
	info, err = os.Lstat(dbPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state database must be a private regular file")
	}
	settings := url.Values{"_pragma": {"busy_timeout(5000)"}}
	if options.ReadOnly {
		settings.Set("mode", "ro")
	} else {
		settings.Add("_pragma", "journal_mode(WAL)")
		settings.Add("_pragma", "synchronous(FULL)")
		settings.Set("_txlock", "immediate")
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: dbPath, RawQuery: settings.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{directory: journal, db: db, logAge: DefaultLogAge, logBytes: DefaultLogBytes, compress: true, now: time.Now}
	if options.LogAge > 0 {
		store.logAge = options.LogAge
	}
	if options.LogBytes != nil {
		store.logBytes = *options.LogBytes
	}
	if options.Now != nil {
		store.now = options.Now
	}
	if options.Compress != nil {
		store.compress = *options.Compress
	}
	if store.logAge < DefaultLogAge || store.logBytes < 0 {
		_ = db.Close()
		return nil, errors.New("invalid log retention settings")
	}
	if !options.ReadOnly {
		_, err = db.Exec(schema)
	} else {
		err = db.Ping()
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS owner (slot INTEGER PRIMARY KEY CHECK(slot=1), name TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS generations (id INTEGER PRIMARY KEY, body BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS preparation_failures (
 project TEXT NOT NULL, zone TEXT NOT NULL, subnet TEXT NOT NULL, observed INTEGER NOT NULL, body BLOB NOT NULL,
 PRIMARY KEY(project,zone,subnet)
);
CREATE TABLE IF NOT EXISTS attempts (
 id TEXT PRIMARY KEY, body BLOB NOT NULL, created INTEGER NOT NULL, cleaned INTEGER NOT NULL DEFAULT 0,
 next_seq INTEGER NOT NULL DEFAULT 1, guest_seq INTEGER NOT NULL DEFAULT 0, guest_digest BLOB,
 next_byte INTEGER NOT NULL DEFAULT 0, pruned_byte INTEGER NOT NULL DEFAULT 0,
 finalized INTEGER NOT NULL DEFAULT 0, expired INTEGER NOT NULL DEFAULT 0, incomplete INTEGER NOT NULL DEFAULT 0,
 stored INTEGER NOT NULL DEFAULT 0, evicted INTEGER NOT NULL DEFAULT 0, dropped INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS records (
 id TEXT NOT NULL, seq INTEGER NOT NULL, timestamp INTEGER NOT NULL, source TEXT NOT NULL,
 data BLOB NOT NULL, size INTEGER NOT NULL, cost INTEGER NOT NULL, worker_start INTEGER NOT NULL,
 compressed INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(id,seq));
CREATE INDEX IF NOT EXISTS attempts_oldest ON attempts(finalized,created);
CREATE TABLE IF NOT EXISTS preparation_resources (key TEXT PRIMARY KEY, body BLOB NOT NULL);
`

func (store *Store) Close() error { return store.db.Close() }
func (store *Store) lock(name string) (func(), error) {
	file, err := os.OpenFile(filepath.Join(store.directory, name), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("another process holds %s: %w", name, err)
	}
	return func() { _ = file.Close() }, nil
}

func (store *Store) Catalog(ctx context.Context) (Generation, error) {
	var raw []byte
	err := store.db.QueryRowContext(ctx, `SELECT body FROM generations ORDER BY id DESC LIMIT 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Generation{Images: []VerifiedImage{}}, nil
	}
	if err != nil {
		return Generation{}, err
	}
	var generation Generation
	if err := json.Unmarshal(raw, &generation); err != nil {
		return Generation{}, err
	}
	return generation, generation.validate()
}

func (store *Store) generations(ctx context.Context) ([]Generation, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT body FROM generations ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var generations []Generation
	for rows.Next() {
		var raw []byte
		var generation Generation
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &generation); err != nil {
			return nil, err
		}
		if err := generation.validate(); err != nil {
			return nil, err
		}
		generations = append(generations, generation)
	}
	return generations, rows.Err()
}

func (store *Store) activate(ctx context.Context, generation Generation) error {
	data, err := json.Marshal(generation)
	if err != nil {
		return err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO generations(body) VALUES (?)`, data); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM preparation_failures WHERE project=? AND zone=? AND subnet=?`, generation.Project, generation.Zone, generation.Subnet); err != nil {
		return err
	}
	return tx.Commit()
}

func (store *Store) recordPreparationFailure(ctx context.Context, request Preparation, failure PreparationFailure) error {
	data, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	_, err = store.db.ExecContext(ctx, `INSERT INTO preparation_failures VALUES(?,?,?,?,?)
 ON CONFLICT(project,zone,subnet) DO UPDATE SET observed=excluded.observed,body=excluded.body`, request.Project, request.Zone, request.Subnet, failure.At.UnixNano(), data)
	return err
}

func (store *Store) LastPreparationFailure(ctx context.Context, project, zone, subnet string) (*PreparationFailure, error) {
	var exists bool
	if err := store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='preparation_failures')`).Scan(&exists); err != nil || !exists {
		return nil, err
	}
	var raw []byte
	err := store.db.QueryRowContext(ctx, `SELECT body FROM preparation_failures
 WHERE (?='' OR project=?) AND (?='' OR zone=?) AND (?='' OR subnet=?) ORDER BY observed DESC LIMIT 1`, project, project, zone, zone, subnet, subnet).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var failure PreparationFailure
	if err := json.Unmarshal(raw, &failure); err != nil {
		return nil, err
	}
	return &failure, nil
}

type Attempt struct {
	LaunchID            string        `json:"launch_id"`
	Job                 api.JobRef    `json:"job"`
	Owner               string        `json:"owner"`
	Scope               Scope         `json:"scope"`
	VM                  string        `json:"vm"`
	RequestID           string        `json:"request_id"`
	Challenge           string        `json:"challenge"`
	Image               VerifiedImage `json:"image"`
	InstanceID          string        `json:"instance_id,omitempty"`
	DiskID              string        `json:"disk_id,omitempty"`
	Operation           string        `json:"operation,omitempty"`
	CreatedAt           time.Time     `json:"created_at"`
	ReadyBy             time.Time     `json:"ready_by"`
	AdmittedAt          time.Time     `json:"admitted_at,omitempty"`
	RedeemedAt          time.Time     `json:"redeemed_at,omitempty"`
	StartedAt           time.Time     `json:"started_at,omitempty"`
	CompletedAt         time.Time     `json:"completed_at,omitempty"`
	DeletionRequestedAt time.Time     `json:"deletion_requested_at,omitempty"`
	AbsentSince         time.Time     `json:"absence_first_observed_at,omitempty"`
	LastEvidenceCheck   time.Time     `json:"last_evidence_check,omitempty"`
	MissingAt           time.Time     `json:"missing_at,omitempty"`
	CleanedAt           time.Time     `json:"cleaned_at,omitempty"`
	Status              string        `json:"status"`
	ExitCode            *int          `json:"exit_code"`
	ExitSignal          int           `json:"exit_signal,omitempty"`
	Cause               string        `json:"infrastructure_cause,omitempty"`
	CleanupIssue        string        `json:"cleanup_issue,omitempty"`
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readAttempt(ctx context.Context, query queryer, id string) (Attempt, error) {
	var raw []byte
	var attempt Attempt
	if err := query.QueryRowContext(ctx, `SELECT body FROM attempts WHERE id=?`, id).Scan(&raw); err != nil {
		return attempt, err
	}
	err := json.Unmarshal(raw, &attempt)
	return attempt, err
}
func (store *Store) Attempt(ctx context.Context, id string) (Attempt, error) {
	return readAttempt(ctx, store.db, id)
}

func (store *Store) Attempts(ctx context.Context, activeOnly bool) ([]Attempt, error) {
	query := `SELECT body FROM attempts`
	if activeOnly {
		query += ` WHERE cleaned=0`
	}
	rows, err := store.db.QueryContext(ctx, query+` ORDER BY created DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attempts := []Attempt{}
	for rows.Next() {
		var raw []byte
		var attempt Attempt
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &attempt); err != nil {
			return nil, err
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

func (store *Store) reserve(ctx context.Context, attempt Attempt, capacity int) (bool, error) {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM attempts WHERE cleaned=0`).Scan(&active); err != nil {
		return false, err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM attempts WHERE id=?`, attempt.LaunchID).Scan(&exists); err != nil {
		return false, err
	}
	if exists != 0 {
		return false, errDuplicate
	}
	if active >= capacity {
		return false, nil
	}
	raw, err := json.Marshal(attempt)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO attempts(id,body,created) VALUES (?,?,?)`, attempt.LaunchID, raw, attempt.CreatedAt.UnixNano()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func writeAttempt(ctx context.Context, tx *sql.Tx, attempt Attempt) error {
	raw, err := json.Marshal(attempt)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE attempts SET body=?,cleaned=? WHERE id=?`, raw, !attempt.CleanedAt.IsZero(), attempt.LaunchID)
	return err
}

func (store *Store) mutate(ctx context.Context, id string, update func(*Attempt) error) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	attempt, err := readAttempt(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := update(&attempt); err != nil {
		return err
	}
	if err := writeAttempt(ctx, tx, attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func token(scope, id string, seq uint64) string {
	digest := sha256.Sum256([]byte(scope + "\x00" + id))
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%x:%d", digest[:16], seq)))
}
func parseToken(scope, id, value string) (uint64, error) {
	if len(value) > 128 {
		return 0, api.ErrLaunchLogCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return 0, api.ErrLaunchLogCursor
	}
	_, seqText, found := strings.Cut(string(raw), ":")
	seq, err := strconv.ParseUint(seqText, 10, 63)
	if !found || err != nil || seq == 0 || token(scope, id, seq) != value {
		return 0, api.ErrLaunchLogCursor
	}
	return seq, nil
}

func (store *Store) cursorScope(id string) string { return store.directory }

func scanRecord(rows *sql.Rows) (api.LaunchLogRecord, int64, error) {
	var record api.LaunchLogRecord
	var timestamp, offset, size int64
	var compressed bool
	if err := rows.Scan(&record.Sequence, &timestamp, &record.Source, &record.Data, &offset, &size, &compressed); err != nil {
		return record, 0, err
	}
	record.Timestamp = time.Unix(0, timestamp).UTC()
	if compressed {
		reader, err := newRecordReader(record.Data)
		if err != nil {
			return record, 0, err
		}
		defer reader.Close()
		record.Data, err = io.ReadAll(io.LimitReader(reader, api.MaxLogRecordBytes+1))
		if err != nil {
			return record, 0, err
		}
	}
	if int64(len(record.Data)) != size {
		return record, 0, errors.New("corrupt log record")
	}
	return record, offset, nil
}

func (store *Store) bindOwner(ctx context.Context, owner string) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO owner(slot,name) VALUES (1,?)`, owner); err != nil {
		return err
	}
	var actual string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM owner WHERE slot=1`).Scan(&actual); err != nil {
		return err
	}
	if actual != owner {
		return errors.New("state directory is bound to a different owner")
	}
	return tx.Commit()
}
