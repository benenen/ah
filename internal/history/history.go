// Package history persists copy attempts independently of connection configuration.
package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// Record contains copy metadata only; credentials and key contents must never be supplied.
type Record struct {
	ID             int64     `json:"id"`
	Source         string    `json:"source"`
	Destination    string    `json:"destination"`
	Cwd            string    `json:"cwd"`
	ConfigPath     string    `json:"config_path"`
	KnownHosts     string    `json:"known_hosts"`
	KeyPath        string    `json:"key_path"`
	Force          bool      `json:"force"`
	Recursive      bool      `json:"recursive"`
	Resume         bool      `json:"resume"`
	PreserveTimes  bool      `json:"preserve_times"`
	Fast           bool      `json:"fast"`
	BandwidthLimit int64     `json:"bwlimit"`
	Sync           bool      `json:"sync"`
	Delete         bool      `json:"delete"`
	BackupKeep     int       `json:"backup_keep"`
	Exclude        []string  `json:"exclude"`
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
	Status         string    `json:"status"`
	Bytes          int64     `json:"bytes"`
	Error          string    `json:"error"`
}

type Store struct{ db *sql.DB }

func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate history directory: %w", err)
	}
	return filepath.Join(dir, "ah", "history.db"), nil
}

// Open creates a private SQLite file, retaining existing parent directory permissions.
// One connection per handle and SQLite's busy timeout serialize concurrent writers.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("history database path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve history path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, fmt.Errorf("create history directory: %w", err)
	}
	if err := prepareFile(abs); err != nil {
		return nil, fmt.Errorf("prepare history file: %w", err)
	}
	uri := url.URL{Scheme: "file", Path: abs}
	params := url.Values{}
	params.Set("_pragma", "busy_timeout(5000)")
	uri.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open history database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS copy_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source TEXT NOT NULL, destination TEXT NOT NULL, cwd TEXT NOT NULL,
		config_path TEXT NOT NULL, known_hosts TEXT NOT NULL, key_path TEXT NOT NULL,
		force INTEGER NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER,
		status TEXT NOT NULL CHECK(status IN ('running','success','failed','canceled')),
		bytes INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
		search_paths TEXT NOT NULL, search_error TEXT NOT NULL DEFAULT '',
		recursive INTEGER NOT NULL DEFAULT 0, backup_keep INTEGER NOT NULL DEFAULT 0
	)`)
	if err == nil {
		err = addColumns(db)
	}
	if err == nil {
		// SQLite orders equal index keys by rowid (our INTEGER PRIMARY KEY id).
		_, err = db.Exec("CREATE INDEX IF NOT EXISTS copy_history_status ON copy_history(status)")
	}
	if err != nil {
		return nil, fmt.Errorf("initialize history database: %w", errors.Join(err, db.Close()))
	}
	return &Store{db: db}, nil
}

// addColumns upgrades databases created before recursive copies and backups;
// old rows default to a plain, backup-free copy.
func addColumns(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('copy_history')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return errors.Join(err, rows.Close())
		}
		have[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !have["exclude_patterns"] {
		if _, err := db.Exec(`ALTER TABLE copy_history ADD COLUMN exclude_patterns TEXT NOT NULL DEFAULT '[]'`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	for _, column := range []string{"recursive", "backup_keep", "resume", "sync", "delete_extra", "preserve_times", "fast", "bwlimit"} {
		if !have[column] {
			// Concurrent openers may race to add the column; losing is harmless.
			if _, err := db.Exec(`ALTER TABLE copy_history ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// Begin records a running attempt. A crash leaves that state intact for inspection.
func (s *Store) Begin(ctx context.Context, r Record) (int64, error) {
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now().UTC()
	}
	patterns, err := json.Marshal(r.Exclude)
	if err != nil {
		return 0, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO copy_history
		(source,destination,cwd,config_path,known_hosts,key_path,force,recursive,backup_keep,started_at,status,search_paths,exclude_patterns,resume,sync,delete_extra,preserve_times,fast,bwlimit)
		VALUES (?,?,?,?,?,?,?,?,?,?,'running',?,?,?,?,?,?,?,?)`, r.Source, r.Destination, r.Cwd, r.ConfigPath, r.KnownHosts, r.KeyPath, r.Force, r.Recursive, r.BackupKeep, r.StartedAt.UnixNano(), strings.ToLower(r.Source+"\n"+r.Destination), string(patterns), r.Resume, r.Sync, r.Delete, r.PreserveTimes, r.Fast, r.BandwidthLimit)
	if err != nil {
		return 0, fmt.Errorf("record copy attempt: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read history ID: %w", err)
	}
	return id, nil
}

// Finish only transitions a running attempt to a terminal status.
// Callers completing canceled work should supply a fresh, bounded context.
func (s *Store) Finish(ctx context.Context, id int64, bytes int64, status, errorText string) error {
	if status != "success" && status != "failed" && status != "canceled" {
		return fmt.Errorf("invalid copy history status %q", status)
	}
	if bytes < 0 {
		return errors.New("copy history bytes must not be negative")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE copy_history SET finished_at=?,bytes=?,status=?,error=?,search_error=? WHERE id=? AND status='running'`, time.Now().UTC().UnixNano(), bytes, status, errorText, strings.ToLower(errorText), id)
	if err != nil {
		return fmt.Errorf("finish copy history: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check copy history update: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("history record %d is missing or already finished", id)
	}
	return nil
}

const recordColumns = `id,source,destination,cwd,config_path,known_hosts,key_path,force,recursive,backup_keep,started_at,finished_at,status,bytes,error,exclude_patterns,resume,sync,delete_extra,preserve_times,fast,bwlimit`

func scanRecord(row interface{ Scan(...any) error }) (Record, error) {
	var r Record
	var started int64
	var finished sql.NullInt64
	var patterns string
	err := row.Scan(&r.ID, &r.Source, &r.Destination, &r.Cwd, &r.ConfigPath, &r.KnownHosts, &r.KeyPath, &r.Force, &r.Recursive, &r.BackupKeep, &started, &finished, &r.Status, &r.Bytes, &r.Error, &patterns, &r.Resume, &r.Sync, &r.Delete, &r.PreserveTimes, &r.Fast, &r.BandwidthLimit)
	if err != nil {
		return Record{}, err
	}
	if err := json.Unmarshal([]byte(patterns), &r.Exclude); err != nil {
		return Record{}, fmt.Errorf("decode history excludes: %w", err)
	}
	r.StartedAt = time.Unix(0, started).UTC()
	if finished.Valid {
		r.FinishedAt = time.Unix(0, finished.Int64).UTC()
	}
	return r, nil
}

func (s *Store) Get(ctx context.Context, id int64) (Record, error) {
	r, err := scanRecord(s.db.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM copy_history WHERE id=?`, id))
	if err != nil {
		return Record{}, fmt.Errorf("get history record %d: %w", id, err)
	}
	return r, nil
}

// Search ANDs whitespace-separated, case-insensitive literal substrings across
// paths, status and error. Results are newest first; limit must be between 1 and 1000.
type SearchOptions struct {
	Status, Connection string
	After, Before      time.Time
}

func (s *Store) Search(ctx context.Context, query string, limit int) ([]Record, error) {
	return s.SearchFiltered(ctx, query, limit, SearchOptions{})
}

func (s *Store) SearchFiltered(ctx context.Context, query string, limit int, opts SearchOptions) (records []Record, err error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("history limit must be between 1 and 1000")
	}
	statement := `SELECT ` + recordColumns + ` FROM copy_history WHERE 1=1`
	args := []any{}
	escape := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	for _, token := range strings.Fields(strings.ToLower(query)) {
		statement += ` AND (search_paths LIKE ? ESCAPE '\' OR status LIKE ? ESCAPE '\' OR search_error LIKE ? ESCAPE '\')`
		pattern := "%" + escape.Replace(token) + "%"
		args = append(args, pattern, pattern, pattern)
	}
	if opts.Status != "" {
		switch opts.Status {
		case "running", "success", "failed", "canceled":
		default:
			return nil, fmt.Errorf("invalid history status %q", opts.Status)
		}
		statement += ` AND status=?`
		args = append(args, opts.Status)
	}
	if opts.Connection != "" {
		statement += ` AND (substr(source,1,?)=? OR substr(destination,1,?)=?)`
		prefix := opts.Connection + ":"
		n := utf8.RuneCountInString(prefix)
		args = append(args, n, prefix, n, prefix)
	}
	if !opts.After.IsZero() {
		statement += ` AND started_at>=?`
		args = append(args, opts.After.UnixNano())
	}
	if !opts.Before.IsZero() {
		statement += ` AND started_at<?`
		args = append(args, opts.Before.UnixNano())
	}
	statement += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("search history: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		r, scanErr := scanRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("read history result: %w", scanErr)
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate history results: %w", err)
	}
	return records, nil
}

type CleanOptions struct {
	FailedOnly bool
	Before     time.Time
}

// Clean removes terminal records while preserving in-flight copy bookkeeping.
// Keep the SQLite sequence so deleted history IDs cannot refer to new copies.
func (s *Store) Clean(ctx context.Context, opts CleanOptions) (int64, error) {
	query := `DELETE FROM copy_history WHERE status IN ('success','failed','canceled')`
	var args []any
	if opts.FailedOnly {
		query += " AND status = ?"
		args = append(args, "failed")
	}
	if !opts.Before.IsZero() {
		query += " AND started_at < ?"
		args = append(args, opts.Before.UnixNano())
	}
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("clean copy history: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count cleaned history: %w", err)
	}
	return count, nil
}
