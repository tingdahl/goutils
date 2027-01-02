//go:build !exclude_sqlite

package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/storage"
	_ "modernc.org/sqlite"
)

const (
	// EnvSQLiteStoragePath is the environment variable configuring the SQLite storage file path.
	EnvSQLiteStoragePath = config.EnvSQLiteStoragePath

	// DriverName is the registered driver name for SQLite storage.
	DriverName = "sqlite"

	// MaxReadObjectSizeBytes limits the maximum object payload read into memory to prevent OOM (100 MB).
	MaxReadObjectSizeBytes int64 = 100 << 20
)

var (
	// ErrObjectTooLarge is returned when reading an object exceeding MaxReadObjectSizeBytes.
	ErrObjectTooLarge = errors.New("storage: object exceeds maximum permitted read size (100 MB)")

	// ErrInvalidObjectKey is returned when an object key is empty, unsafe, or invalid.
	ErrInvalidObjectKey = errors.New("sqlite: invalid object key")
)

func init() {
	storage.RegisterDriver(DriverName, Init)
}

// Init validates configuration and sets NewSQLiteStorageClient as the storage constructor.
func Init() error {
	if strings.TrimSpace(config.GetSQLiteStoragePath()) == "" {
		return fmt.Errorf("sqlite: %s environment variable must be configured", EnvSQLiteStoragePath)
	}
	client, err := NewSQLiteStorageClient(nil)
	if err != nil {
		return err
	}
	if sc, ok := client.(*SQLiteStorageClient); ok {
		if err := sc.Close(); err != nil {
			return err
		}
	}
	storage.SetStorageConstructor(NewSQLiteStorageClient)
	return nil
}

type dbPoolEntry struct {
	db   *sql.DB
	refs int
}

var (
	dbPoolMu sync.Mutex
	dbPool   = make(map[string]*dbPoolEntry)
)

func openPooledDB(absPath string) (*sql.DB, error) {
	dbPoolMu.Lock()
	defer dbPoolMu.Unlock()

	if entry, ok := dbPool[absPath]; ok {
		entry.refs++
		return entry.db, nil
	}

	parentDir := filepath.Dir(absPath)
	if err := os.MkdirAll(parentDir, 0700); err != nil {
		return nil, fmt.Errorf("sqlite: failed to create parent directory %s: %w", parentDir, err)
	}

	db, err := sql.Open("sqlite", absPath)
	if err != nil {
		return nil, fmt.Errorf("sqlite: failed to open database %s: %w", absPath, err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=DELETE;",
		"PRAGMA synchronous=FULL;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite: failed to set pragma %q: %w", p, err)
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS objects (
		key          TEXT PRIMARY KEY,
		data         BLOB NOT NULL,
		revision     TEXT NOT NULL,
		content_type TEXT NOT NULL DEFAULT '',
		updated_at   INTEGER NOT NULL
	);`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: failed to initialize schema: %w", err)
	}

	dbPool[absPath] = &dbPoolEntry{db: db, refs: 1}
	return db, nil
}

func releasePooledDB(absPath string, db *sql.DB) error {
	dbPoolMu.Lock()
	defer dbPoolMu.Unlock()

	entry, ok := dbPool[absPath]
	if !ok || entry.db != db {
		return nil
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(dbPool, absPath)
		return entry.db.Close()
	}
	return nil
}

// ClosePath closes and removes any pooled SQLite database connection for path.
func ClosePath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return err
	}

	dbPoolMu.Lock()
	entry, ok := dbPool[absPath]
	if ok {
		delete(dbPool, absPath)
	}
	dbPoolMu.Unlock()

	if !ok {
		return nil
	}
	return entry.db.Close()
}

// SQLiteStorageClient implements storage.StorageClient backed by a single SQLite database file.
type SQLiteStorageClient struct {
	dbPath  string
	db      *sql.DB
	maxRead int64
	mu      sync.Mutex
	closed  bool
}

func getOptVal(opts map[string]string, key string) string {
	if opts != nil {
		if v, ok := opts[key]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return config.GetConfigString(key)
}

// NewSQLiteStorageClient creates a new SQLiteStorageClient configured via opts or SQLITE_STORAGE_PATH.
func NewSQLiteStorageClient(opts map[string]string) (storage.StorageClient, error) {
	rawPath := strings.TrimSpace(getOptVal(opts, EnvSQLiteStoragePath))
	if rawPath == "" {
		return nil, fmt.Errorf("sqlite: %s is required but not set", EnvSQLiteStoragePath)
	}

	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, fmt.Errorf("sqlite: invalid database path %q: %w", rawPath, err)
	}

	db, err := openPooledDB(absPath)
	if err != nil {
		return nil, err
	}

	return &SQLiteStorageClient{
		dbPath:  absPath,
		db:      db,
		maxRead: MaxReadObjectSizeBytes,
	}, nil
}

// Path returns the resolved absolute filesystem path of the SQLite database file.
func (c *SQLiteStorageClient) Path() string {
	return c.dbPath
}

// SaveAs writes a compacted, atomic snapshot of the SQLite database to destPath
// using VACUUM INTO and a sibling temporary file rename.
func (c *SQLiteStorageClient) SaveAs(ctx context.Context, destPath string) error {
	trimmed := strings.TrimSpace(destPath)
	if trimmed == "" {
		return errors.New("sqlite: destination path cannot be empty")
	}

	absDest, err := filepath.Abs(trimmed)
	if err != nil {
		return fmt.Errorf("sqlite: invalid destination path %q: %w", destPath, err)
	}
	if absDest == c.dbPath {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(absDest), 0700); err != nil {
		return fmt.Errorf("sqlite: failed to create destination directory: %w", err)
	}

	tmpPath := absDest + ".tmp"
	_ = os.Remove(tmpPath)

	c.mu.Lock()
	_, execErr := c.db.ExecContext(ctx, "VACUUM INTO ?", tmpPath)
	c.mu.Unlock()
	if execErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sqlite: failed to snapshot database to %s: %w", absDest, execErr)
	}

	if err := os.Rename(tmpPath, absDest); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sqlite: failed to move snapshot to %s: %w", absDest, err)
	}

	return nil
}

// Close releases this client's reference to the underlying SQLite connection.
func (c *SQLiteStorageClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return releasePooledDB(c.dbPath, c.db)
}

func validateObjectKey(object string) error {
	if object == "" {
		return fmt.Errorf("%w: key cannot be empty", ErrInvalidObjectKey)
	}
	if strings.HasPrefix(object, "/") || strings.HasSuffix(object, "/") {
		return fmt.Errorf("%w: key %q must not start or end with '/'", ErrInvalidObjectKey, object)
	}
	if strings.ContainsRune(object, '\\') {
		return fmt.Errorf("%w: key %q must not contain '\\'", ErrInvalidObjectKey, object)
	}
	for i := 0; i < len(object); i++ {
		b := object[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: key %q contains control characters", ErrInvalidObjectKey, object)
		}
	}
	for _, seg := range strings.Split(object, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: key %q contains invalid path segment %q", ErrInvalidObjectKey, object, seg)
		}
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// GetCurrentRevision returns the stored SHA-256 revision for an object, or ("", nil) if absent.
func (c *SQLiteStorageClient) GetCurrentRevision(ctx context.Context, object string) (string, error) {
	if err := validateObjectKey(object); err != nil {
		return "", err
	}

	var rev string
	err := c.db.QueryRowContext(ctx, "SELECT revision FROM objects WHERE key = ?", object).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rev, nil
}

// readRawObjectWithContentType reads the raw stored bytes, revision, and content type without decompression.
func (c *SQLiteStorageClient) readRawObjectWithContentType(ctx context.Context, object string) ([]byte, string, string, error) {
	if err := validateObjectKey(object); err != nil {
		return nil, "", "", err
	}

	var data []byte
	var rev string
	var contentType string
	err := c.db.QueryRowContext(ctx, "SELECT data, revision, content_type FROM objects WHERE key = ?", object).Scan(&data, &rev, &contentType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", "", fmt.Errorf("sqlite: object %s not found: %w", object, os.ErrNotExist)
	}
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(data)) > c.maxRead {
		return nil, "", "", ErrObjectTooLarge
	}
	if data == nil {
		data = []byte{}
	}
	return data, rev, contentType, nil
}

// ReadRawObject reads the raw stored bytes without decompression.
func (c *SQLiteStorageClient) ReadRawObject(ctx context.Context, object string) ([]byte, string, error) {
	data, rev, _, err := c.readRawObjectWithContentType(ctx, object)
	return data, rev, err
}

// ReadObject reads an object from SQLite storage, decompressing Zstandard payloads when the key ends with .zst.
func (c *SQLiteStorageClient) ReadObject(ctx context.Context, object string) ([]byte, string, error) {
	raw, rev, err := c.ReadRawObject(ctx, object)
	if err != nil {
		return nil, "", err
	}
	if storage.IsZstdKey(object) {
		decompressed, err := storage.DecompressZstd(raw)
		if err != nil {
			return nil, "", fmt.Errorf("failed to decompress zstd payload for %s: %w", object, err)
		}
		if decompressed == nil {
			decompressed = []byte{}
		}
		return decompressed, rev, nil
	}
	return raw, rev, nil
}

func (c *SQLiteStorageClient) writePayloadWithContentType(ctx context.Context, object string, payload []byte, contentType string, checkRevision bool, expectedRev string) (string, error) {
	if err := validateObjectKey(object); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if payload == nil {
		payload = []byte{}
	}

	newRev := sha256Hex(payload)
	nowMs := time.Now().UnixMilli()
	ctype := strings.TrimSpace(contentType)
	if ctype == "" {
		ctype = storage.ContentTypeFromKey(object)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if !checkRevision {
		_, err := c.db.ExecContext(ctx, `
			INSERT INTO objects (key, data, revision, content_type, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				data = excluded.data,
				revision = excluded.revision,
				content_type = excluded.content_type,
				updated_at = excluded.updated_at
		`, object, payload, newRev, ctype, nowMs)
		if err != nil {
			return "", err
		}
		return newRev, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var currentRev string
	scanErr := tx.QueryRowContext(ctx, "SELECT revision FROM objects WHERE key = ?", object).Scan(&currentRev)
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		if expectedRev != storage.NoRevision {
			return "", storage.RevisionWriteError
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO objects (key, data, revision, content_type, updated_at)
			VALUES (?, ?, ?, ?, ?)
		`, object, payload, newRev, ctype, nowMs); err != nil {
			return "", err
		}
	case scanErr == nil:
		if expectedRev == storage.NoRevision || currentRev != expectedRev {
			return "", storage.RevisionWriteError
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE objects SET data = ?, revision = ?, content_type = ?, updated_at = ?
			WHERE key = ? AND revision = ?
		`, payload, newRev, ctype, nowMs, object, expectedRev); err != nil {
			return "", err
		}
	default:
		return "", scanErr
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	return newRev, nil
}

// WriteObject writes data to SQLite storage, compressing with Zstandard if the key ends with .zst.
func (c *SQLiteStorageClient) WriteObject(ctx context.Context, object string, data []byte) (string, error) {
	payload := data
	if storage.IsZstdKey(object) {
		compressed, err := storage.CompressZstd(data)
		if err != nil {
			return "", fmt.Errorf("failed to compress zstd payload for %s: %w", object, err)
		}
		payload = compressed
	}
	return c.writePayloadWithContentType(ctx, object, payload, "", false, "")
}

// WriteRawObject writes raw data directly to SQLite storage without compression.
func (c *SQLiteStorageClient) WriteRawObject(ctx context.Context, object string, data []byte) (string, error) {
	return c.writePayloadWithContentType(ctx, object, data, "", false, "")
}

// writeRawObjectWithContentType writes raw data directly to SQLite storage with an explicit Content-Type.
func (c *SQLiteStorageClient) writeRawObjectWithContentType(ctx context.Context, object string, data []byte, contentType string) (string, error) {
	return c.writePayloadWithContentType(ctx, object, data, contentType, false, "")
}

// WriteObjectIfRevisionMatch conditionally writes data if the existing object's SHA-256 revision matches.
func (c *SQLiteStorageClient) WriteObjectIfRevisionMatch(ctx context.Context, object string, data []byte, revision string) (string, error) {
	payload := data
	if storage.IsZstdKey(object) {
		compressed, err := storage.CompressZstd(data)
		if err != nil {
			return "", fmt.Errorf("failed to compress zstd payload for %s: %w", object, err)
		}
		payload = compressed
	}
	return c.writePayloadWithContentType(ctx, object, payload, "", true, revision)
}

// DeleteObject removes an object from SQLite storage idempotently.
func (c *SQLiteStorageClient) DeleteObject(ctx context.Context, object string) error {
	if err := validateObjectKey(object); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, "DELETE FROM objects WHERE key = ?", object)
	return err
}

// ListObjects lists objects matching a prefix sorted lexicographically by key.
func (c *SQLiteStorageClient) ListObjects(ctx context.Context, prefix string) ([]storage.StorageObject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		rows *sql.Rows
		err  error
	)
	if prefix == "" {
		rows, err = c.db.QueryContext(ctx, "SELECT key, updated_at FROM objects ORDER BY key ASC")
	} else {
		rows, err = c.db.QueryContext(ctx, "SELECT key, updated_at FROM objects WHERE substr(key, 1, length(?)) = ? ORDER BY key ASC", prefix, prefix)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var objects []storage.StorageObject
	for rows.Next() {
		var key string
		var updatedMs int64
		if err := rows.Scan(&key, &updatedMs); err != nil {
			return nil, err
		}
		objects = append(objects, storage.StorageObject{
			Key:          key,
			LastModified: time.UnixMilli(updatedMs),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return objects, nil
}

// ListPrefixes lists directory-like common prefixes for a delimiter.
func (c *SQLiteStorageClient) ListPrefixes(ctx context.Context, prefix string, delimiter string) ([]string, error) {
	if delimiter == "" {
		return nil, nil
	}

	objects, err := c.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}

	set := make(map[string]struct{})
	for _, obj := range objects {
		rest := obj.Key[len(prefix):]
		if idx := strings.Index(rest, delimiter); idx >= 0 {
			set[prefix+rest[:idx+len(delimiter)]] = struct{}{}
		}
	}

	if len(set) == 0 {
		return nil, nil
	}
	prefixes := make([]string, 0, len(set))
	for p := range set {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	return prefixes, nil
}
