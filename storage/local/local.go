//go:build !exclude_local

package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/storage"
)

const (
	// EnvLocalStorageDir is the environment variable configuring the base directory for local storage.
	EnvLocalStorageDir = config.EnvLocalStorageDir

	// DriverName is the registered driver name for local storage.
	DriverName = "local"

	objectsSubdir = "objects"
	locksSubdir   = ".locks"
	stagingSubdir = ".staging"

	// MaxReadObjectSizeBytes limits the maximum object payload read into memory to prevent OOM (100 MB).
	MaxReadObjectSizeBytes int64 = 100 << 20
)

var (
	// ErrObjectTooLarge is returned when reading an object exceeding MaxReadObjectSizeBytes.
	ErrObjectTooLarge = errors.New("storage: object exceeds maximum permitted read size (100 MB)")

	// ErrInvalidObjectKey is returned when an object key is empty, unsafe, or invalid across OSes.
	ErrInvalidObjectKey = errors.New("local: invalid object key")
)

func init() {
	storage.RegisterDriver(DriverName, Init)
}

// Init validates configuration and sets NewLocalStorageClient as the storage constructor.
func Init() error {
	if strings.TrimSpace(config.GetLocalStorageDir()) == "" {
		return fmt.Errorf("local: %s environment variable must be configured", EnvLocalStorageDir)
	}
	if _, err := NewLocalStorageClient(nil); err != nil {
		return err
	}
	storage.SetStorageConstructor(NewLocalStorageClient)
	return nil
}

type fsOps interface {
	OpenTemp(path string) (*os.File, error)
	WriteTemp(f *os.File, data []byte) (int, error)
	SyncFile(f *os.File) error
	CloseFile(f *os.File) error
	DurableRename(src, dst string) error
	SyncDir(dir string) error
	Remove(path string) error
	MkdirAll(dir string, perm os.FileMode) error
}

type realFSOps struct{}

func (realFSOps) OpenTemp(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
}

func (realFSOps) WriteTemp(f *os.File, data []byte) (int, error) {
	return f.Write(data)
}

func (realFSOps) SyncFile(f *os.File) error {
	return f.Sync()
}

func (realFSOps) CloseFile(f *os.File) error {
	return f.Close()
}

func (realFSOps) DurableRename(src, dst string) error {
	return osDurableRename(src, dst)
}

func (realFSOps) SyncDir(dir string) error {
	return osSyncDir(dir)
}

func (realFSOps) Remove(path string) error {
	return osRemove(path)
}

func (realFSOps) MkdirAll(dir string, perm os.FileMode) error {
	return os.MkdirAll(dir, perm)
}

// Process-global ref-counted per-key RWMutex so multiple LocalStorageClient instances
// in the same process serialize properly before touching OS file locks.
type keyMutexEntry struct {
	mu   sync.RWMutex
	refs int
}

var (
	keyMutexMu    sync.Mutex
	keyMutexTable = make(map[string]*keyMutexEntry)
)

func getKeyMutexEntry(mapKey string) *keyMutexEntry {
	keyMutexMu.Lock()
	defer keyMutexMu.Unlock()
	entry, ok := keyMutexTable[mapKey]
	if !ok {
		entry = &keyMutexEntry{}
		keyMutexTable[mapKey] = entry
	}
	entry.refs++
	return entry
}

func releaseKeyMutexEntry(mapKey string, entry *keyMutexEntry) {
	keyMutexMu.Lock()
	defer keyMutexMu.Unlock()
	entry.refs--
	if entry.refs == 0 {
		if cur, ok := keyMutexTable[mapKey]; ok && cur == entry {
			delete(keyMutexTable, mapKey)
		}
	}
}

// LocalStorageClient implements storage.StorageClient backed by a local filesystem directory.
type LocalStorageClient struct {
	baseDir    string
	objectsDir string
	locksDir   string
	stagingDir string
	fs         fsOps
	maxRead    int64
}

func getOptVal(opts map[string]string, key string) string {
	if opts != nil {
		if v, ok := opts[key]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return config.GetConfigString(key)
}

// NewLocalStorageClient creates a new LocalStorageClient configured via opts or LOCAL_STORAGE_DIR.
func NewLocalStorageClient(opts map[string]string) (storage.StorageClient, error) {
	return newLocalStorageClient(opts, realFSOps{})
}

func newLocalStorageClient(opts map[string]string, fsImpl fsOps) (*LocalStorageClient, error) {
	rawDir := strings.TrimSpace(getOptVal(opts, EnvLocalStorageDir))
	if rawDir == "" {
		return nil, fmt.Errorf("local: %s is required but not set", EnvLocalStorageDir)
	}

	absBase, err := filepath.Abs(rawDir)
	if err != nil {
		return nil, fmt.Errorf("local: invalid base directory %q: %w", rawDir, err)
	}

	if fsImpl == nil {
		fsImpl = realFSOps{}
	}

	c := &LocalStorageClient{
		baseDir:    absBase,
		objectsDir: filepath.Join(absBase, objectsSubdir),
		locksDir:   filepath.Join(absBase, locksSubdir),
		stagingDir: filepath.Join(absBase, stagingSubdir),
		fs:         fsImpl,
		maxRead:    MaxReadObjectSizeBytes,
	}

	for _, dir := range []string{c.baseDir, c.objectsDir, c.locksDir, c.stagingDir} {
		if err := c.fs.MkdirAll(dir, 0750); err != nil {
			return nil, fmt.Errorf("local: failed to create directory %s: %w", dir, err)
		}
	}

	c.sweepStaging()

	return c, nil
}

var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true,
	"COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true,
	"LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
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

	segments := strings.Split(object, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: key %q contains invalid path segment %q", ErrInvalidObjectKey, object, seg)
		}
		if strings.ContainsAny(seg, `<>:"|?*`) {
			return fmt.Errorf("%w: key %q contains forbidden character in segment %q", ErrInvalidObjectKey, object, seg)
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return fmt.Errorf("%w: key %q segment %q must not end with '.' or space", ErrInvalidObjectKey, object, seg)
		}
		base := seg
		if dotIdx := strings.IndexByte(seg, '.'); dotIdx >= 0 {
			base = seg[:dotIdx]
		}
		if windowsReservedNames[strings.ToUpper(base)] {
			return fmt.Errorf("%w: key %q contains reserved name %q", ErrInvalidObjectKey, object, seg)
		}
	}

	return nil
}

func hashObjectKey(object string) string {
	sum := sha256.Sum256([]byte(object))
	return hex.EncodeToString(sum[:])
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *LocalStorageClient) resolveObjectPath(object string) (objPath string, keyHash string, err error) {
	if err := validateObjectKey(object); err != nil {
		return "", "", err
	}
	relPath := filepath.FromSlash(object)
	fullPath := filepath.Join(c.objectsDir, relPath)
	relCheck, err := filepath.Rel(c.objectsDir, fullPath)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: path escapes objects root", ErrInvalidObjectKey)
	}
	return fullPath, hashObjectKey(object), nil
}

func (c *LocalStorageClient) lockKey(ctx context.Context, keyHash string, exclusive bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mapKey := c.baseDir + "\x00" + keyHash
	entry := getKeyMutexEntry(mapKey)

	acquired := false
	backoff := 50 * time.Microsecond
	const maxBackoff = 5 * time.Millisecond

	for !acquired {
		if err := ctx.Err(); err != nil {
			releaseKeyMutexEntry(mapKey, entry)
			return nil, err
		}
		if exclusive {
			acquired = entry.mu.TryLock()
		} else {
			acquired = entry.mu.TryRLock()
		}
		if acquired {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			releaseKeyMutexEntry(mapKey, entry)
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}

	lockPath := filepath.Join(c.locksDir, keyHash+".lock")
	lockFile, err := osAcquireFileLock(ctx, lockPath, exclusive, false)
	if err != nil {
		if exclusive {
			entry.mu.Unlock()
		} else {
			entry.mu.RUnlock()
		}
		releaseKeyMutexEntry(mapKey, entry)
		return nil, err
	}

	return func() {
		_ = osReleaseFileLock(lockFile)
		if exclusive {
			entry.mu.Unlock()
		} else {
			entry.mu.RUnlock()
		}
		releaseKeyMutexEntry(mapKey, entry)
	}, nil
}

func (c *LocalStorageClient) tryLockKeyEX(keyHash string) (func(), bool) {
	mapKey := c.baseDir + "\x00" + keyHash
	entry := getKeyMutexEntry(mapKey)
	if !entry.mu.TryLock() {
		releaseKeyMutexEntry(mapKey, entry)
		return nil, false
	}

	lockPath := filepath.Join(c.locksDir, keyHash+".lock")
	lockFile, err := osAcquireFileLock(context.Background(), lockPath, true, true)
	if err != nil {
		entry.mu.Unlock()
		releaseKeyMutexEntry(mapKey, entry)
		return nil, false
	}

	return func() {
		_ = osReleaseFileLock(lockFile)
		entry.mu.Unlock()
		releaseKeyMutexEntry(mapKey, entry)
	}, true
}

// sweepStaging removes orphaned .tmp files in .staging whose matching per-key lock is not held.
// Active writers always hold the exclusive per-key lock for the full lifetime of their .tmp file,
// so concurrent startups never disturb in-flight writes.
func (c *LocalStorageClient) sweepStaging() {
	entries, err := os.ReadDir(c.stagingDir)
	if err != nil {
		return
	}
	removed := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".tmp") {
			continue
		}
		keyHash := strings.TrimSuffix(name, ".tmp")
		if len(keyHash) != 64 {
			continue
		}
		unlock, ok := c.tryLockKeyEX(keyHash)
		if !ok {
			continue
		}
		tmpPath := filepath.Join(c.stagingDir, name)
		if err := c.fs.Remove(tmpPath); err == nil {
			removed = true
		}
		unlock()
	}
	if removed {
		_ = c.fs.SyncDir(c.stagingDir)
	}
}

func (c *LocalStorageClient) mkdirAllAndSync(root, targetDir string) error {
	if targetDir == root {
		return nil
	}
	rel, err := filepath.Rel(root, targetDir)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		parent := cur
		cur = filepath.Join(cur, p)
		_, statErr := os.Stat(cur)
		existed := statErr == nil
		if err := c.fs.MkdirAll(cur, 0750); err != nil {
			return err
		}
		if !existed {
			if err := c.fs.SyncDir(parent); err != nil {
				return err
			}
		}
	}
	return nil
}

func hashFileContents(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// GetCurrentRevision returns the SHA-256 hex digest of the object, or "" if it does not exist.
func (c *LocalStorageClient) GetCurrentRevision(ctx context.Context, object string) (string, error) {
	objPath, keyHash, err := c.resolveObjectPath(object)
	if err != nil {
		return "", err
	}

	unlock, err := c.lockKey(ctx, keyHash, false)
	if err != nil {
		return "", err
	}
	defer unlock()

	rev, err := hashFileContents(objPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return rev, nil
}

// ReadRawObject reads raw object bytes without Zstandard decompression and returns its SHA-256 revision.
func (c *LocalStorageClient) ReadRawObject(ctx context.Context, object string) ([]byte, string, error) {
	objPath, keyHash, err := c.resolveObjectPath(object)
	if err != nil {
		return nil, "", err
	}

	unlock, err := c.lockKey(ctx, keyHash, false)
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	f, err := os.Open(objPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("local: object %s not found: %w", object, os.ErrNotExist)
		}
		return nil, "", err
	}

	data, readErr := io.ReadAll(io.LimitReader(f, c.maxRead+1))
	closeErr := f.Close()
	if readErr != nil {
		return nil, "", readErr
	}
	if closeErr != nil {
		return nil, "", closeErr
	}
	if int64(len(data)) > c.maxRead {
		return nil, "", ErrObjectTooLarge
	}

	return data, sha256Hex(data), nil
}

// ReadObject reads object data, automatically decompressing Zstandard if the key ends with .zst.
func (c *LocalStorageClient) ReadObject(ctx context.Context, object string) ([]byte, string, error) {
	data, rev, err := c.ReadRawObject(ctx, object)
	if err != nil {
		return nil, "", err
	}

	if storage.IsZstdKey(object) {
		decompressed, err := storage.DecompressZstd(data)
		if err != nil {
			return nil, "", fmt.Errorf("failed to decompress zstd payload for %s: %w", object, err)
		}
		data = decompressed
	}

	return data, rev, nil
}

func (c *LocalStorageClient) writeBytes(ctx context.Context, object string, payload []byte, checkRev bool, expectedRev string) (string, error) {
	objPath, keyHash, err := c.resolveObjectPath(object)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	newRev := sha256Hex(payload)

	unlock, err := c.lockKey(ctx, keyHash, true)
	if err != nil {
		return "", err
	}
	defer unlock()

	if checkRev {
		currentRev, err := hashFileContents(objPath)
		if err != nil {
			if os.IsNotExist(err) {
				currentRev = ""
			} else {
				return "", err
			}
		}
		if currentRev != expectedRev {
			return "", storage.RevisionWriteError
		}
	}

	objParentDir := filepath.Dir(objPath)
	if err := c.mkdirAllAndSync(c.objectsDir, objParentDir); err != nil {
		return "", fmt.Errorf("local: failed to create parent directory: %w", err)
	}

	tmpPath := filepath.Join(c.stagingDir, keyHash+".tmp")
	f, err := c.fs.OpenTemp(tmpPath)
	if err != nil {
		return "", fmt.Errorf("local: failed to open staging file: %w", err)
	}

	committed := false
	fileClosed := false
	defer func() {
		if !fileClosed && f != nil {
			_ = c.fs.CloseFile(f)
		}
		if !committed {
			_ = c.fs.Remove(tmpPath)
		}
	}()

	written := 0
	for written < len(payload) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, writeErr := c.fs.WriteTemp(f, payload[written:])
		written += n
		if writeErr != nil {
			return "", fmt.Errorf("local: failed writing staging file: %w", writeErr)
		}
		if n == 0 {
			return "", errors.New("local: short write to staging file")
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := c.fs.SyncFile(f); err != nil {
		return "", fmt.Errorf("local: failed syncing staging file: %w", err)
	}

	if err := c.fs.CloseFile(f); err != nil {
		fileClosed = true
		return "", fmt.Errorf("local: failed closing staging file: %w", err)
	}
	fileClosed = true

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := c.fs.DurableRename(tmpPath, objPath); err != nil {
		return "", fmt.Errorf("local: failed committing object %s: %w", object, err)
	}
	committed = true

	if err := c.fs.SyncDir(objParentDir); err != nil {
		return "", fmt.Errorf("local: failed syncing directory %s: %w", objParentDir, err)
	}

	return newRev, nil
}

// WriteObject writes data to local storage, compressing with Zstandard if the key ends with .zst.
func (c *LocalStorageClient) WriteObject(ctx context.Context, object string, data []byte) (string, error) {
	payload := data
	if storage.IsZstdKey(object) {
		compressed, err := storage.CompressZstd(data)
		if err != nil {
			return "", fmt.Errorf("failed to compress zstd payload for %s: %w", object, err)
		}
		payload = compressed
	}
	return c.writeBytes(ctx, object, payload, false, "")
}

// WriteRawObject writes raw data directly to local storage without compression.
func (c *LocalStorageClient) WriteRawObject(ctx context.Context, object string, data []byte) (string, error) {
	return c.writeBytes(ctx, object, data, false, "")
}

// WriteObjectIfRevisionMatch conditionally writes data if the existing object's SHA-256 revision matches.
func (c *LocalStorageClient) WriteObjectIfRevisionMatch(ctx context.Context, object string, data []byte, revision string) (string, error) {
	payload := data
	if storage.IsZstdKey(object) {
		compressed, err := storage.CompressZstd(data)
		if err != nil {
			return "", fmt.Errorf("failed to compress zstd payload for %s: %w", object, err)
		}
		payload = compressed
	}
	return c.writeBytes(ctx, object, payload, true, revision)
}

// DeleteObject removes an object from local storage idempotently.
func (c *LocalStorageClient) DeleteObject(ctx context.Context, object string) error {
	objPath, keyHash, err := c.resolveObjectPath(object)
	if err != nil {
		return err
	}

	unlock, err := c.lockKey(ctx, keyHash, true)
	if err != nil {
		return err
	}
	defer unlock()

	if err := c.fs.Remove(objPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return c.fs.SyncDir(filepath.Dir(objPath))
}

// ListObjects lists objects matching a prefix sorted lexicographically by key.
func (c *LocalStorageClient) ListObjects(ctx context.Context, prefix string) ([]storage.StorageObject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var objects []storage.StorageObject
	err := filepath.WalkDir(c.objectsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(c.objectsDir, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if strings.HasPrefix(key, prefix) {
			info, err := d.Info()
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			objects = append(objects, storage.StorageObject{
				Key:          key,
				LastModified: info.ModTime(),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(objects, func(i, j int) bool {
		return objects[i].Key < objects[j].Key
	})
	return objects, nil
}

// ListPrefixes lists directory-like common prefixes for a delimiter.
func (c *LocalStorageClient) ListPrefixes(ctx context.Context, prefix string, delimiter string) ([]string, error) {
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
