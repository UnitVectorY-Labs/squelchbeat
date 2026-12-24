package collector

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

// Outbox implements the local SQLite outbox and WAV store per docs/COLLECTORS.md.
type Outbox struct {
	stateDir             string
	audioDir             string
	maxBytes             int64
	minFreeBytes         int64
	overflowPolicy       string // "stop_capture" or "drop_oldest"
	ackedRetentionHours  int

	mu sync.Mutex
	db *sql.DB

	sessionID uuid.UUID
}

type OutboxConfig struct {
	StateDir            string
	MaxBytes            int64
	MinFreeBytes        int64
	OverflowPolicy      string
	AckedRetentionHours int
}

type PendingCall struct {
	TransmissionID string
	BeginCall      *collectorv1.BeginCall
	WAVRelPath     string
	SizeBytes      int64
	Attempts       int
}

type PendingEvent struct {
	ID             int64
	TransmissionID string
	Revision       int64
	Snapshot       *collectorv1.EventSnapshot
	Attempts       int
}

type OutboxStats struct {
	PendingCalls     int64
	PendingEvents    int64
	Bytes            int64
	DiskFreeBytes    int64
	DroppedItems     int64
	QuarantinedItems int64
	OldestPendingAt  *time.Time
}

// OpenOutbox initializes the SQLite outbox in WAL mode with synchronous=FULL
// and resets any interrupted 'sending' records back to 'pending'.
func OpenOutbox(cfg OutboxConfig) (*Outbox, error) {
	if cfg.StateDir == "" {
		cfg.StateDir = "/var/lib/squelchbeat-collector"
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 2 << 30 // 2 GiB default
	}
	if cfg.MinFreeBytes <= 0 {
		cfg.MinFreeBytes = 1 << 30 // 1 GiB reserve
	}
	if cfg.OverflowPolicy == "" {
		cfg.OverflowPolicy = "stop_capture"
	}

	audioDir := filepath.Join(cfg.StateDir, "audio")
	if err := os.MkdirAll(audioDir, 0o755); err != nil {
		return nil, fmt.Errorf("create outbox audio dir: %w", err)
	}

	dbPath := filepath.Join(cfg.StateDir, "outbox.sqlite")
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open outbox sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	schema := `
	CREATE TABLE IF NOT EXISTS collector_state (
		k TEXT PRIMARY KEY,
		v TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS call_uploads (
		transmission_id TEXT PRIMARY KEY,
		source_key TEXT UNIQUE,
		begin_proto BLOB NOT NULL,
		wav_rel_path TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		sha256 BLOB NOT NULL,
		state TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		acked_call_id TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		acked_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_call_uploads_state ON call_uploads(state, next_attempt_at, created_at);

	CREATE TABLE IF NOT EXISTS event_uploads (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		transmission_id TEXT NOT NULL,
		source_key TEXT UNIQUE,
		revision INTEGER NOT NULL,
		snapshot_proto BLOB NOT NULL,
		state TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_event_uploads_state ON event_uploads(state, next_attempt_at, created_at);

	CREATE TABLE IF NOT EXISTS server_updates (
		update_sequence INTEGER PRIMARY KEY,
		payload BLOB NOT NULL,
		applied_at INTEGER NOT NULL
	);
	`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init outbox schema: %w", err)
	}

	// Recover interrupted 'sending' rows back to 'pending'.
	_, _ = db.Exec("UPDATE call_uploads SET state = 'pending' WHERE state = 'sending'")
	_, _ = db.Exec("UPDATE event_uploads SET state = 'pending' WHERE state = 'sending'")

	// Generate monotonic UUIDv7 session ID for this process start.
	sessID := uuid.Must(uuid.NewV7())
	_, _ = db.Exec("INSERT OR REPLACE INTO collector_state (k, v) VALUES ('session_id', ?)", sessID.String())
	_, _ = db.Exec("INSERT OR IGNORE INTO collector_state (k, v) VALUES ('last_update_sequence', '0')")
	_, _ = db.Exec("INSERT OR IGNORE INTO collector_state (k, v) VALUES ('dropped_items', '0')")

	return &Outbox{
		stateDir:            cfg.StateDir,
		audioDir:            audioDir,
		maxBytes:            cfg.MaxBytes,
		minFreeBytes:        cfg.MinFreeBytes,
		overflowPolicy:      cfg.OverflowPolicy,
		ackedRetentionHours: cfg.AckedRetentionHours,
		db:                  db,
		sessionID:           sessID,
	}, nil
}

func (o *Outbox) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.db.Close()
}

func (o *Outbox) SessionID() uuid.UUID {
	return o.sessionID
}

func (o *Outbox) LastUpdateSequence() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	var v string
	if err := o.db.QueryRow("SELECT v FROM collector_state WHERE k = 'last_update_sequence'").Scan(&v); err != nil {
		return 0
	}
	var seq int64
	_, _ = fmt.Sscanf(v, "%d", &seq)
	return seq
}

func (o *Outbox) ApplyServerUpdate(seq int64, payload []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	tx, err := o.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("INSERT OR IGNORE INTO server_updates (update_sequence, payload, applied_at) VALUES (?, ?, ?)",
		seq, payload, time.Now().Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO collector_state (k, v) VALUES ('last_update_sequence', ?)", fmt.Sprintf("%d", seq)); err != nil {
		return err
	}
	return tx.Commit()
}

// HasSourceKey reports whether a decoder file/key has already been ingested into the outbox.
func (o *Outbox) HasSourceKey(sourceKey string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	var c int
	_ = o.db.QueryRow("SELECT (SELECT COUNT(*) FROM call_uploads WHERE source_key = ?) + (SELECT COUNT(*) FROM event_uploads WHERE source_key = ?)", sourceKey, sourceKey).Scan(&c)
	return c > 0
}

// EnqueueCall durably copies WAV bytes into the local audio store and commits the outbox row.
func (o *Outbox) EnqueueCall(sourceKey string, bc *collectorv1.BeginCall, wavBytes []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if err := o.enforceCapacityLocked(int64(len(wavBytes))); err != nil {
		return err
	}

	sum := sha256.Sum256(wavBytes)
	bc.AudioSizeBytes = int64(len(wavBytes))
	bc.AudioSha256 = sum[:]
	protoBytes, err := proto.Marshal(bc)
	if err != nil {
		return err
	}

	relPath := bc.TransmissionId + ".wav"
	absPath := filepath.Join(o.audioDir, relPath)
	tmpPath := absPath + ".tmp"
	if err := os.WriteFile(tmpPath, wavBytes, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	_, err = o.db.Exec(`
		INSERT OR IGNORE INTO call_uploads (
			transmission_id, source_key, begin_proto, wav_rel_path, size_bytes, sha256, state, created_at
		) VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)
	`, bc.TransmissionId, sourceKey, protoBytes, relPath, int64(len(wavBytes)), sum[:], time.Now().Unix())
	return err
}

// EnqueueEvent durably records an RF event snapshot in the outbox.
func (o *Outbox) EnqueueEvent(sourceKey string, ev *collectorv1.EventSnapshot) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	protoBytes, err := proto.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = o.db.Exec(`
		INSERT OR IGNORE INTO event_uploads (
			transmission_id, source_key, revision, snapshot_proto, state, created_at
		) VALUES (?, ?, ?, ?, 'pending', ?)
	`, ev.TransmissionId, sourceKey, ev.Revision, protoBytes, time.Now().Unix())
	return err
}

func (o *Outbox) NextPendingCalls(limit int) ([]PendingCall, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now().Unix()
	rows, err := o.db.Query(`
		SELECT transmission_id, begin_proto, wav_rel_path, size_bytes, attempts
		FROM call_uploads
		WHERE state = 'pending' AND next_attempt_at <= ?
		ORDER BY created_at ASC
		LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingCall
	for rows.Next() {
		var pc PendingCall
		var raw []byte
		if err := rows.Scan(&pc.TransmissionID, &raw, &pc.WAVRelPath, &pc.SizeBytes, &pc.Attempts); err != nil {
			return nil, err
		}
		var bc collectorv1.BeginCall
		if err := proto.Unmarshal(raw, &bc); err != nil {
			continue
		}
		pc.BeginCall = &bc
		out = append(out, pc)
	}
	return out, nil
}

func (o *Outbox) ReadWAV(relPath string) ([]byte, error) {
	return os.ReadFile(filepath.Join(o.audioDir, relPath))
}

func (o *Outbox) MarkCallSending(txID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, _ = o.db.Exec("UPDATE call_uploads SET state = 'sending', attempts = attempts + 1 WHERE transmission_id = ?", txID)
}

func (o *Outbox) MarkCallAcked(txID, callID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var relPath string
	_ = o.db.QueryRow("SELECT wav_rel_path FROM call_uploads WHERE transmission_id = ?", txID).Scan(&relPath)
	_, _ = o.db.Exec("UPDATE call_uploads SET state = 'acked', acked_call_id = ?, acked_at = ? WHERE transmission_id = ?",
		callID, time.Now().Unix(), txID)
	if o.ackedRetentionHours <= 0 && relPath != "" {
		_ = os.Remove(filepath.Join(o.audioDir, relPath))
	}
}

func (o *Outbox) MarkCallRetry(txID, errMsg string, delay time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := time.Now().Add(delay).Unix()
	_, _ = o.db.Exec("UPDATE call_uploads SET state = 'pending', next_attempt_at = ?, last_error = ? WHERE transmission_id = ?",
		next, errMsg, txID)
}

func (o *Outbox) MarkCallQuarantined(txID, errMsg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, _ = o.db.Exec("UPDATE call_uploads SET state = 'quarantined', last_error = ? WHERE transmission_id = ?", errMsg, txID)
}

func (o *Outbox) NextPendingEvents(limit int) ([]PendingEvent, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now().Unix()
	rows, err := o.db.Query(`
		SELECT id, transmission_id, revision, snapshot_proto, attempts
		FROM event_uploads
		WHERE state = 'pending' AND next_attempt_at <= ?
		ORDER BY created_at ASC
		LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingEvent
	for rows.Next() {
		var pe PendingEvent
		var raw []byte
		if err := rows.Scan(&pe.ID, &pe.TransmissionID, &pe.Revision, &raw, &pe.Attempts); err != nil {
			return nil, err
		}
		var ev collectorv1.EventSnapshot
		if err := proto.Unmarshal(raw, &ev); err != nil {
			continue
		}
		pe.Snapshot = &ev
		out = append(out, pe)
	}
	return out, nil
}

func (o *Outbox) MarkEventsAcked(ids []int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, id := range ids {
		_, _ = o.db.Exec("UPDATE event_uploads SET state = 'acked' WHERE id = ?", id)
	}
}

func (o *Outbox) MarkEventsRetry(ids []int64, errMsg string, delay time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := time.Now().Add(delay).Unix()
	for _, id := range ids {
		_, _ = o.db.Exec("UPDATE event_uploads SET state = 'pending', attempts = attempts + 1, next_attempt_at = ?, last_error = ? WHERE id = ?",
			next, errMsg, id)
	}
}

func (o *Outbox) MarkEventsQuarantined(ids []int64, errMsg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, id := range ids {
		_, _ = o.db.Exec("UPDATE event_uploads SET state = 'quarantined', last_error = ? WHERE id = ?", errMsg, id)
	}
}

func (o *Outbox) Stats() OutboxStats {
	o.mu.Lock()
	defer o.mu.Unlock()
	var st OutboxStats
	_ = o.db.QueryRow("SELECT COUNT(*), COALESCE(SUM(size_bytes), 0) FROM call_uploads WHERE state IN ('pending', 'sending')").Scan(&st.PendingCalls, &st.Bytes)
	_ = o.db.QueryRow("SELECT COUNT(*) FROM event_uploads WHERE state IN ('pending', 'sending')").Scan(&st.PendingEvents)
	_ = o.db.QueryRow("SELECT (SELECT COUNT(*) FROM call_uploads WHERE state = 'quarantined') + (SELECT COUNT(*) FROM event_uploads WHERE state = 'quarantined')").Scan(&st.QuarantinedItems)

	var oldestSec sql.NullInt64
	_ = o.db.QueryRow("SELECT MIN(created_at) FROM call_uploads WHERE state IN ('pending', 'sending')").Scan(&oldestSec)
	if oldestSec.Valid && oldestSec.Int64 > 0 {
		t := time.Unix(oldestSec.Int64, 0).UTC()
		st.OldestPendingAt = &t
	}

	var droppedStr string
	if err := o.db.QueryRow("SELECT v FROM collector_state WHERE k = 'dropped_items'").Scan(&droppedStr); err == nil {
		_, _ = fmt.Sscanf(droppedStr, "%d", &st.DroppedItems)
	}

	st.DiskFreeBytes = freeDiskBytes(o.stateDir)
	return st
}

func (o *Outbox) enforceCapacityLocked(incomingBytes int64) error {
	free := freeDiskBytes(o.stateDir)
	var curBytes int64
	_ = o.db.QueryRow("SELECT COALESCE(SUM(size_bytes), 0) FROM call_uploads WHERE state IN ('pending', 'sending', 'quarantined')").Scan(&curBytes)

	overBudget := curBytes+incomingBytes > o.maxBytes || (free > 0 && free-incomingBytes < o.minFreeBytes)
	if !overBudget {
		return nil
	}
	if o.overflowPolicy != "drop_oldest" {
		return errors.New("outbox capacity reached (stop_capture)")
	}

	// Evict oldest pending calls until under budget.
	for curBytes+incomingBytes > o.maxBytes {
		var txID, relPath string
		var sz int64
		err := o.db.QueryRow("SELECT transmission_id, wav_rel_path, size_bytes FROM call_uploads WHERE state = 'pending' ORDER BY created_at ASC LIMIT 1").Scan(&txID, &relPath, &sz)
		if err != nil {
			return errors.New("outbox full and no evictable pending calls")
		}
		_, _ = o.db.Exec("DELETE FROM call_uploads WHERE transmission_id = ?", txID)
		_ = os.Remove(filepath.Join(o.audioDir, relPath))
		curBytes -= sz
		_, _ = o.db.Exec("UPDATE collector_state SET v = CAST(CAST(v AS INTEGER) + 1 AS TEXT) WHERE k = 'dropped_items'")
	}
	return nil
}

func freeDiskBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
