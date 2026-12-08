package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type sqliteHistoryDB struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

type sqliteAuditDB struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

func openSQLiteWithRecovery(dbPath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create db directory: %w", err)
	}
	tryOpen := func() (*sql.DB, error) {
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;"); err != nil {
			_ = db.Close()
			return nil, err
		}
		var integrity string
		if err := db.QueryRow("PRAGMA integrity_check;").Scan(&integrity); err != nil {
			_ = db.Close()
			return nil, err
		}
		if integrity != "ok" {
			_ = db.Close()
			return nil, fmt.Errorf("database integrity check failed: %s", integrity)
		}
		return db, nil
	}

	db, err := tryOpen()
	if err != nil {
		if _, statErr := os.Stat(dbPath); statErr == nil {
			backup := fmt.Sprintf("%s.corrupt.%s", dbPath, time.Now().UTC().Format("20060102_150405"))
			_ = os.Rename(dbPath, backup)
		}
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		db, err = tryOpen()
		if err != nil {
			return nil, err
		}
	}
	return db, nil
}

func openHistoryDB(dbPath string) (*sqliteHistoryDB, error) {
	db, err := openSQLiteWithRecovery(dbPath)
	if err != nil {
		return nil, err
	}
	const schema = `
CREATE TABLE IF NOT EXISTS history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	method TEXT NOT NULL,
	url TEXT NOT NULL,
	status INTEGER,
	status_text TEXT,
	time_ms INTEGER,
	size_bytes INTEGER,
	timestamp TEXT NOT NULL,
	collection_path TEXT,
	request_name TEXT,
	request_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_history_timestamp ON history(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_history_url ON history(url);
CREATE INDEX IF NOT EXISTS idx_history_method ON history(method);

CREATE TABLE IF NOT EXISTS monitor_results (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	monitor_id TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	total_requests INTEGER NOT NULL,
	total_passed INTEGER NOT NULL,
	total_failed INTEGER NOT NULL,
	total_time_ms INTEGER NOT NULL,
	status TEXT NOT NULL,
	error TEXT
);
CREATE INDEX IF NOT EXISTS idx_monitor_results_monitor ON monitor_results(monitor_id, timestamp DESC);
`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("history db migration failed: %w", err)
	}
	return &sqliteHistoryDB{db: db, path: dbPath}, nil
}

func (h *sqliteHistoryDB) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return nil
	}
	err := h.db.Close()
	h.db = nil
	return err
}

func (h *sqliteHistoryDB) Checkpoint() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return nil
	}
	_, err := h.db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
	return err
}

func (h *sqliteHistoryDB) Insert(e HistoryEntry) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return 0, fmt.Errorf("history db is closed")
	}
	res, err := h.db.Exec(
		`INSERT INTO history (method, url, status, status_text, time_ms, size_bytes, timestamp, collection_path, request_name, request_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Method,
		e.URL,
		nullableIntPtr(e.Status),
		nullableStrPtr(e.StatusText),
		nullableInt64Ptr(e.TimeMs),
		nullableInt64Ptr(e.SizeBytes),
		e.Timestamp,
		nullableStrPtr(e.CollectionPath),
		nullableStrPtr(e.RequestName),
		e.RequestJSON,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (h *sqliteHistoryDB) List(limit, offset int) ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return []HistoryEntry{}, nil
	}
	rows, err := h.db.Query(
		`SELECT id, method, url, status, status_text, time_ms, size_bytes, timestamp, collection_path, request_name, request_json
		 FROM history ORDER BY timestamp DESC, id DESC LIMIT ? OFFSET ?`,
		limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHistoryRows(rows)
}

func (h *sqliteHistoryDB) Search(query string, limit int) ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return []HistoryEntry{}, nil
	}
	pattern := "%" + query + "%"
	rows, err := h.db.Query(
		`SELECT id, method, url, status, status_text, time_ms, size_bytes, timestamp, collection_path, request_name, request_json
		 FROM history
		 WHERE url LIKE ? OR method LIKE ? OR COALESCE(request_name, '') LIKE ?
		 ORDER BY timestamp DESC, id DESC LIMIT ?`,
		pattern, pattern, pattern, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHistoryRows(rows)
}

func (h *sqliteHistoryDB) Clear() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return nil
	}
	_, err := h.db.Exec("DELETE FROM history")
	return err
}

func (h *sqliteHistoryDB) Delete(id int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return nil
	}
	_, err := h.db.Exec("DELETE FROM history WHERE id = ?", id)
	return err
}

func (h *sqliteHistoryDB) InsertMonitorResult(r MonitorResult) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return 0, fmt.Errorf("history db is closed")
	}
	res, err := h.db.Exec(
		`INSERT INTO monitor_results (monitor_id, timestamp, total_requests, total_passed, total_failed, total_time_ms, status, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.MonitorID, r.Timestamp, r.TotalRequests, r.TotalPassed, r.TotalFailed, int64(r.TotalTimeMs), r.Status, nullableStrPtr(r.Error),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (h *sqliteHistoryDB) ListMonitorResults(monitorID string, limit int) ([]MonitorResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db == nil {
		return []MonitorResult{}, nil
	}
	rows, err := h.db.Query(
		`SELECT id, monitor_id, timestamp, total_requests, total_passed, total_failed, total_time_ms, status, error
		 FROM monitor_results WHERE monitor_id = ? ORDER BY timestamp DESC, id DESC LIMIT ?`,
		monitorID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MonitorResult, 0)
	for rows.Next() {
		var r MonitorResult
		var timeMs int64
		var errVal sql.NullString
		if scanErr := rows.Scan(&r.ID, &r.MonitorID, &r.Timestamp, &r.TotalRequests, &r.TotalPassed, &r.TotalFailed, &timeMs, &r.Status, &errVal); scanErr != nil {
			return nil, scanErr
		}
		r.TotalTimeMs = uint64(timeMs)
		if errVal.Valid {
			s := errVal.String
			r.Error = &s
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanHistoryRows(rows *sql.Rows) ([]HistoryEntry, error) {
	out := make([]HistoryEntry, 0)
	for rows.Next() {
		var e HistoryEntry
		var status sql.NullInt64
		var statusText sql.NullString
		var timeMs sql.NullInt64
		var sizeBytes sql.NullInt64
		var colPath sql.NullString
		var reqName sql.NullString
		if err := rows.Scan(
			&e.ID, &e.Method, &e.URL, &status, &statusText, &timeMs, &sizeBytes,
			&e.Timestamp, &colPath, &reqName, &e.RequestJSON,
		); err != nil {
			return nil, err
		}
		if status.Valid {
			v := int(status.Int64)
			e.Status = &v
		}
		if statusText.Valid {
			v := statusText.String
			e.StatusText = &v
		}
		if timeMs.Valid {
			v := timeMs.Int64
			e.TimeMs = &v
		}
		if sizeBytes.Valid {
			v := sizeBytes.Int64
			e.SizeBytes = &v
		}
		if colPath.Valid {
			v := colPath.String
			e.CollectionPath = &v
		}
		if reqName.Valid {
			v := reqName.String
			e.RequestName = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func openAuditDB(dbPath string) (*sqliteAuditDB, error) {
	db, err := openSQLiteWithRecovery(dbPath)
	if err != nil {
		return nil, err
	}
	const schema = `
CREATE TABLE IF NOT EXISTS audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	timestamp TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_log_timestamp ON audit_log(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_audit_log_action ON audit_log(action);
`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("audit db migration failed: %w", err)
	}
	return &sqliteAuditDB{db: db, path: dbPath}, nil
}

func (a *sqliteAuditDB) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db == nil {
		return nil
	}
	err := a.db.Close()
	a.db = nil
	return err
}

func (a *sqliteAuditDB) Insert(action, target, detail, timestamp string) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db == nil {
		return 0, fmt.Errorf("audit db is closed")
	}
	res, err := a.db.Exec(
		`INSERT INTO audit_log (action, target, detail, timestamp) VALUES (?, ?, ?, ?)`,
		action, target, detail, timestamp,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (a *sqliteAuditDB) List(limit, offset int) ([]AuditEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db == nil {
		return []AuditEntry{}, nil
	}
	rows, err := a.db.Query(
		`SELECT id, action, target, detail, timestamp FROM audit_log ORDER BY timestamp DESC, id DESC LIMIT ? OFFSET ?`,
		limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.Action, &e.Target, &e.Detail, &e.Timestamp); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (a *sqliteAuditDB) Clear() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db == nil {
		return nil
	}
	_, err := a.db.Exec("DELETE FROM audit_log")
	return err
}

func nullableIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableStrPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
