package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/google/uuid"
)

// One exclusive queue per history database. The monotonic sequence is
// scoped to the queue UUID. Only the oldest entry may advance the cursor.
type recoveryQueue struct {
	db      *sql.DB
	owner   string
	dir     string
	strict  bool
	limit   int64
	reserve int64
	failed  bool
}

// EnableRecovery is called before serving traffic. The recovery database
// and the history database may live on independent filesystems.
func (s *SQLiteStore) EnableRecovery(dir string, limit int64, strict bool) error {
	w := s.history
	w.mu.Lock()
	defer w.mu.Unlock()
	if dir == "" || limit < 1_000_000 || limit > 1<<40 || w.closed || w.queue != nil || len(w.pending) > 0 {
		return errors.New("invalid recovery directory, size or store state")
	}
	var historyPath string
	if err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&historyPath); err != nil {
		return err
	}
	if historyPath == "" {
		return errors.New("durable recovery requires a persistent history database")
	}
	q, err := openRecoveryQueue(dir, limit, strict)
	if err != nil {
		return fmt.Errorf("open recovery queue: %w", err)
	}
	if err = q.bind(s.db); err != nil {
		_ = q.db.Close()
		return fmt.Errorf("bind recovery queue: %w", err)
	}
	w.queue = q
	w.stats.Durable = true
	w.stats.CapacityBytes = q.limit
	w.stats.ReserveBytes = q.reserve
	if err = q.db.QueryRow("SELECT count(*),coalesce(sum(length(payload)),0) FROM pending").Scan(&w.stats.Pending, &w.stats.PendingBytes); err != nil {
		w.queue = nil
		_ = q.db.Close()
		return err
	}
	// An unavailable destination must not discard a successfully opened queue.
	if err = s.replayBatch(); err != nil {
		slog.Warn("session history recovery pending", "error", err)
	}
	s.updateRecovery()
	return nil
}

func openRecoveryQueue(dir string, limit int64, strict bool) (*recoveryQueue, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0) {
		return nil, errors.New("recovery directory must be private and not a symlink")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	const queueName = "recovery.db"
	f, err := root.OpenFile(queueName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		if err = f.Close(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err = root.Lstat(queueName)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("recovery.db must be a private regular file")
	}
	name := filepath.ToSlash(filepath.Join(dir, queueName))
	if runtime.GOOS == "windows" {
		name = "/" + name
	}
	uri := url.URL{Scheme: "file", Path: name}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	q := &recoveryQueue{db: db, dir: dir, strict: strict, limit: limit, reserve: limit / 10}
	if err = q.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return q, nil
}

func (q *recoveryQueue) init() error {
	// Check the file type before changing any journal or schema settings.
	var appID int
	var populated bool
	if err := q.db.QueryRow(`SELECT application_id, EXISTS (SELECT 1 FROM sqlite_schema)
		FROM pragma_application_id`).Scan(&appID, &populated); err != nil {
		return err
	}
	if appID != 0x454c5151 && (appID != 0 || populated) {
		return errors.New("recovery.db is not an ELIDA recovery queue")
	}
	// Locking mode alone permits two readers until the first write. Take
	// the exclusive lock now, even on a restart with no pending work.
	// EXTRA also synchronizes the directory after deleting a rollback journal.
	if _, err := q.db.Exec(`PRAGMA locking_mode=EXCLUSIVE;
		PRAGMA journal_mode=DELETE;
		PRAGMA synchronous=EXTRA;
		PRAGMA secure_delete=ON;
		BEGIN EXCLUSIVE;
		COMMIT;`); err != nil {
		return err
	}
	if appID == 0 {
		if _, err := q.db.Exec(`BEGIN IMMEDIATE;
			PRAGMA application_id=0x454c5151;
			CREATE TABLE identity (
				singleton INTEGER PRIMARY KEY CHECK(singleton=1),
				owner TEXT NOT NULL, bound INTEGER NOT NULL, probe INTEGER NOT NULL
			);
			CREATE TABLE pending (
				seq INTEGER PRIMARY KEY AUTOINCREMENT, sid TEXT NOT NULL, payload BLOB NOT NULL
			);
			CREATE INDEX pending_session ON pending(sid);
			INSERT INTO identity VALUES(1,?,0,0);
			COMMIT;`, uuid.NewString()); err != nil {
			return err
		}
	}
	var pageSize, pages int64
	if err := q.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	maxPages := q.limit / pageSize
	if err := q.db.QueryRow(fmt.Sprintf("PRAGMA max_page_count=%d", maxPages)).Scan(&pages); err != nil {
		return err
	}
	if pages > maxPages {
		return errors.New("existing recovery database exceeds max_size")
	}
	return q.db.QueryRow("SELECT owner FROM identity WHERE singleton=1 AND length(owner)>0").Scan(&q.owner)
}

func (q *recoveryQueue) bind(history *sql.DB) error {
	// The history WAL must be synced before removing a durable queue item.
	if _, err := history.Exec(`PRAGMA synchronous=FULL;
		CREATE TABLE IF NOT EXISTS history_recovery (
			singleton INTEGER PRIMARY KEY CHECK(singleton=1),
			owner TEXT NOT NULL, applied INTEGER NOT NULL
		)`); err != nil {
		return err
	}
	var bound bool
	if err := q.db.QueryRow("SELECT bound FROM identity WHERE singleton=1").Scan(&bound); err != nil {
		return err
	}
	var owner string
	var applied int64
	err := history.QueryRow("SELECT owner,applied FROM history_recovery WHERE singleton=1").Scan(&owner, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		if bound {
			return errors.New("recovery queue belongs to another history database")
		}
		if _, err = history.Exec("INSERT INTO history_recovery VALUES(1,?,0)", q.owner); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if owner != q.owner {
		return errors.New("recovery directory does not match this history database")
	}
	// A stop after the history INSERT can safely finish binding on restart.
	if !bound {
		if _, err = q.db.Exec("UPDATE identity SET bound=1 WHERE singleton=1"); err != nil {
			return err
		}
	}
	// Reject independent restores that would skip unrecorded endings.
	var latest, first int64
	if err = q.db.QueryRow("SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='pending'),0),coalesce(min(seq),0) FROM pending").Scan(&latest, &first); err != nil {
		return err
	}
	if latest < applied || first > applied+1 || (first == 0 && latest != applied) {
		return errors.New("recovery and history backups are out of sync")
	}
	return nil
}

// The replay cursor commits atomically with the history row, events and
// integrity root. A crash after COMMIT but before DELETE repeats only DELETE.
func (q *recoveryQueue) advance(tx *sql.Tx, seq int64) (bool, error) {
	var applied int64
	if err := tx.QueryRow("SELECT applied FROM history_recovery WHERE owner=?", q.owner).Scan(&applied); err != nil {
		return false, err
	}
	if seq <= applied {
		return false, nil
	}
	if seq != applied+1 {
		return false, errors.New("gap in history recovery sequence")
	}
	_, err := tx.Exec("UPDATE history_recovery SET applied=? WHERE owner=?", seq, q.owner)
	return err == nil, err
}

func (q *recoveryQueue) pendingFor(id string) bool {
	var found bool
	err := q.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pending WHERE sid=?)", id).Scan(&found)
	return err != nil || found
}

func (s *SQLiteStore) saveDurable(end sessionEnding) (*SDRIntegrity, error) {
	w := s.history
	q := w.queue
	defer s.updateRecovery()
	payload, err := json.Marshal(end)
	if err == nil {
		_, err = q.db.Exec("INSERT INTO pending(sid,payload) VALUES(?,?)", end.Record.ID, payload)
	}
	if err != nil {
		q.failed = true
		w.stats.QueueFailures++
		// If the queue cannot grow, a direct atomic commit is safe only
		// when the same session has no pending (or uncertain) predecessor.
		if !q.pendingFor(end.Record.ID) {
			integrity, saveErr := s.commitEnding(end, 0)
			if saveErr == nil {
				return integrity, nil
			}
			w.stats.FailedWrites++
			err = errors.Join(err, saveErr)
		}
		w.stats.Dropped++
		return nil, fmt.Errorf("session ending could not be made durable: %w", err)
	}
	w.stats.Pending++
	w.stats.PendingBytes += len(payload)
	if w.stats.Pending > 1 {
		return nil, errHistoryPending
	}
	return s.applyOldest()
}

func (s *SQLiteStore) applyOldest() (*SDRIntegrity, error) {
	w := s.history
	q := w.queue
	var seq int64
	var payload []byte
	if err := q.db.QueryRow("SELECT seq,payload FROM pending ORDER BY seq LIMIT 1").Scan(&seq, &payload); err != nil {
		q.failed = true
		w.stats.QueueFailures++
		return nil, err
	}
	var end sessionEnding
	if err := json.Unmarshal(payload, &end); err != nil {
		q.failed = true
		return nil, err
	}
	integrity, err := s.commitEnding(end, seq)
	if err != nil {
		w.stats.FailedWrites++
		return nil, fmt.Errorf("session ending queued for recovery: %w", err)
	}
	if _, err = q.db.Exec("DELETE FROM pending WHERE seq=?", seq); err != nil {
		q.failed = true
		w.stats.QueueFailures++
		return integrity, fmt.Errorf("history committed, queue cleanup pending: %w", err)
	}
	w.stats.Pending--
	w.stats.PendingBytes -= len(payload)
	return integrity, nil
}

// Bound each pass so replay cannot monopolize the writer during recovery.
func (s *SQLiteStore) replayBatch() error {
	w := s.history
	for n := 0; w.stats.Pending > 0 && n < 32; n++ {
		if _, err := s.applyOldest(); err != nil {
			return err
		}
		w.stats.Recovered++
	}
	return nil
}

func (s *SQLiteStore) updateRecovery() {
	w := s.history
	q := w.queue
	var pageSize, pages, free int64
	err := q.db.QueryRow("SELECT page_size,page_count,freelist_count FROM pragma_page_size,pragma_page_count,pragma_freelist_count").Scan(&pageSize, &pages, &free)
	if err != nil {
		q.failed = true
	}
	w.stats.UsedBytes = (pages - free) * pageSize
	w.stats.AdmissionBlocked = q.strict && (q.failed || w.stats.UsedBytes >= q.limit-q.reserve || !q.hasSpace())
	w.stats.Degraded = w.stats.Pending > 0 || q.failed || w.stats.AdmissionBlocked
	w.publish()
	if w.stats.Degraded && w.timer == nil && !w.closed {
		w.timer = time.AfterFunc(historyRetryInterval, s.retryHistory)
	}
}

func (s *SQLiteStore) retryDurable() {
	w := s.history
	w.timer = nil
	if w.queue.failed {
		// An actual transaction verifies writability even if no items remain.
		_, err := w.queue.db.Exec("UPDATE identity SET probe=1-probe WHERE singleton=1")
		w.queue.failed = err != nil
	}
	if err := s.replayBatch(); err == nil && w.stats.Pending > 0 {
		// Yield the lock between successful batches without throttling
		// catch-up to the much longer retry interval used for failures.
		w.timer = time.AfterFunc(10*time.Millisecond, s.retryHistory)
	}
	s.updateRecovery()
}

// Compare in whole blocks to avoid overflowing the byte count on large
// filesystems. Exactly the reserved amount is insufficient for admission.
func (q *recoveryQueue) aboveReserve(available, blockSize uint64) bool {
	reserve := q.reserve
	if reserve < 0 || blockSize == 0 {
		return false
	}
	return available > uint64(reserve)/blockSize
}

// CanStartSession is only consulted on a new session, never a kill or an
// existing request. Detect volume pressure even before a write has failed.
func (s *SQLiteStore) CanStartSession() bool {
	q := s.history.queue
	if q == nil || !q.strict {
		return true
	}
	if s.HistoryStats().AdmissionBlocked {
		return false
	}
	if q.hasSpace() {
		return true
	}
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	if s.history.closed {
		return false
	}
	s.updateRecovery()
	return !s.history.stats.AdmissionBlocked
}
