//go:build !exclude_sqlite

package sqlite

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/storage"
)

func TestInitAndDriverRegistration(t *testing.T) {
	if _, ok := storage.GetDriver(DriverName); !ok {
		t.Fatalf("expected driver %q to be registered", DriverName)
	}

	t.Setenv(EnvSQLiteStoragePath, "")
	if err := Init(); err == nil {
		t.Fatal("expected Init() error when SQLITE_STORAGE_PATH is unset")
	}

	dbPath := filepath.Join(t.TempDir(), "test.kvittoburken")
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		t.Fatalf("filepath.Abs(%q) failed: %v", dbPath, err)
	}
	t.Setenv(EnvSQLiteStoragePath, dbPath)
	t.Setenv("STORAGE_PROVIDER", DriverName)
	if err := storage.InitFromEnv(); err != nil {
		t.Fatalf("storage.InitFromEnv() failed: %v", err)
	}

	dbPoolMu.Lock()
	_, leaked := dbPool[absPath]
	dbPoolMu.Unlock()
	if leaked {
		t.Fatalf("expected Init() to release its validation handle for %s", absPath)
	}

	client, err := storage.NewStorageClient()
	if err != nil {
		t.Fatalf("storage.NewStorageClient() failed: %v", err)
	}
	sc := client.(*SQLiteStorageClient)
	t.Cleanup(func() { _ = sc.Close() })

	dbPoolMu.Lock()
	entry, ok := dbPool[absPath]
	refs := 0
	if ok {
		refs = entry.refs
	}
	dbPoolMu.Unlock()
	if !ok || refs != 1 {
		t.Fatalf("expected dbPool[%s] to have refs=1 after NewStorageClient, got ok=%v refs=%d", absPath, ok, refs)
	}

	if err := sc.Close(); err != nil {
		t.Fatalf("sc.Close() failed: %v", err)
	}
	dbPoolMu.Lock()
	_, stillOpen := dbPool[absPath]
	dbPoolMu.Unlock()
	if stillOpen {
		t.Fatalf("expected dbPool[%s] to be removed after sc.Close()", absPath)
	}
}

func TestSQLiteStorageClient_CRUDRevisionAndSingleFile(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ledger.kvittoburken")
	rawClient, err := NewSQLiteStorageClient(map[string]string{
		config.EnvSQLiteStoragePath: dbPath,
	})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient failed: %v", err)
	}
	client := rawClient.(*SQLiteStorageClient)
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	// Missing object checks
	rev, err := client.GetCurrentRevision(ctx, "companies/1/missing.pb.zst")
	if err != nil || rev != "" {
		t.Fatalf("GetCurrentRevision missing = (%q, %v), want (\"\", nil)", rev, err)
	}
	if _, _, err := client.ReadObject(ctx, "companies/1/missing.pb.zst"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadObject missing err = %v, want os.ErrNotExist", err)
	}

	// WriteObject with .zst compression and ReadObject decompression
	payload := []byte(strings.Repeat("kvittoburken-sqlite-zstd-", 20))
	rev1, err := client.WriteObject(ctx, "companies/1/accounting.v1.pb.zst", payload)
	if err != nil {
		t.Fatalf("WriteObject(.zst) failed: %v", err)
	}

	rawDiskBytes, rawRev, err := client.ReadRawObject(ctx, "companies/1/accounting.v1.pb.zst")
	if err != nil {
		t.Fatalf("ReadRawObject failed: %v", err)
	}
	if bytes.Equal(rawDiskBytes, payload) {
		t.Fatal("expected stored raw bytes for .zst key to be compressed")
	}
	if rawRev != rev1 {
		t.Errorf("rawRev = %q, want %q", rawRev, rev1)
	}

	got, gotRev, err := client.ReadObject(ctx, "companies/1/accounting.v1.pb.zst")
	if err != nil || !bytes.Equal(got, payload) || gotRev != rev1 {
		t.Fatalf("ReadObject mismatch: got len=%d rev=%q err=%v", len(got), gotRev, err)
	}

	// Optimistic concurrency via WriteObjectIfRevisionMatch
	if _, err := client.WriteObjectIfRevisionMatch(ctx, "companies/1/accounting.v1.pb.zst", []byte("stale"), storage.NoRevision); !errors.Is(err, storage.RevisionWriteError) {
		t.Fatalf("expected RevisionWriteError for NoRevision on existing key, got %v", err)
	}
	if _, err := client.WriteObjectIfRevisionMatch(ctx, "companies/1/accounting.v1.pb.zst", []byte("stale"), "wrong-rev"); !errors.Is(err, storage.RevisionWriteError) {
		t.Fatalf("expected RevisionWriteError for wrong revision, got %v", err)
	}

	updatedPayload := []byte("updated payload")
	rev2, err := client.WriteObjectIfRevisionMatch(ctx, "companies/1/accounting.v1.pb.zst", updatedPayload, rev1)
	if err != nil {
		t.Fatalf("WriteObjectIfRevisionMatch with matching rev failed: %v", err)
	}
	if rev2 == rev1 {
		t.Error("expected revision to advance after update")
	}

	// Create-only with NoRevision on fresh key
	if _, err := client.WriteObjectIfRevisionMatch(ctx, "companies/1/new.v1.pb.zst", []byte("initial"), storage.NoRevision); err != nil {
		t.Fatalf("WriteObjectIfRevisionMatch(NoRevision) on new key failed: %v", err)
	}

	// Verify single-file guarantee on disk (no -wal or -shm files)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "ledger.kvittoburken" {
		t.Fatalf("expected strictly 1 file in directory, got %+v", entries)
	}

	// DeleteObject (and idempotent delete)
	if err := client.DeleteObject(ctx, "companies/1/new.v1.pb.zst"); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
	if err := client.DeleteObject(ctx, "companies/1/new.v1.pb.zst"); err != nil {
		t.Fatalf("idempotent DeleteObject failed: %v", err)
	}
}

func TestSQLiteStorageClient_ListAndHTTP(t *testing.T) {
	setRegisteredRoutePrefix("")
	t.Cleanup(func() { setRegisteredRoutePrefix("") })

	dbPath := filepath.Join(t.TempDir(), "http.kvittoburken")
	rawClient, err := NewSQLiteStorageClient(map[string]string{
		config.EnvSQLiteStoragePath: dbPath,
	})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient failed: %v", err)
	}
	client := rawClient.(*SQLiteStorageClient)
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	keys := []string{
		"companies/100/files/a.pdf",
		"companies/100/files/b.pdf",
		"companies/100/accounting.v1.pb.zst",
		"companies/200/accounting.v1.pb.zst",
		"companies_special/100%/item.txt",
	}
	for _, k := range keys {
		if _, err := client.WriteRawObject(ctx, k, []byte("val-"+k)); err != nil {
			t.Fatalf("WriteRawObject(%q) failed: %v", k, err)
		}
	}

	objs, err := client.ListObjects(ctx, "companies/100/")
	if err != nil || len(objs) != 3 {
		t.Fatalf("ListObjects(companies/100/) = (%d items, %v), want 3", len(objs), err)
	}

	prefixes, err := client.ListPrefixes(ctx, "companies/", "/")
	if err != nil {
		t.Fatalf("ListPrefixes failed: %v", err)
	}
	wantPrefixes := []string{"companies/100/", "companies/200/"}
	if len(prefixes) != len(wantPrefixes) || prefixes[0] != wantPrefixes[0] || prefixes[1] != wantPrefixes[1] {
		t.Fatalf("ListPrefixes = %v, want %v", prefixes, wantPrefixes)
	}

	router := mux.NewRouter()
	if err := RegisterRoutes(router, client); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	if _, err := client.WriteObject(ctx, "companies/100/doc.pb.zst", []byte("compressed-over-http")); err != nil {
		t.Fatalf("WriteObject failed: %v", err)
	}
	link, err := client.GetObjectLink(ctx, "companies/100/doc.pb.zst", 60, "")
	if err != nil || link != "/_storage/companies/100/doc.pb.zst" {
		t.Fatalf("GetObjectLink = (%q, %v)", link, err)
	}

	// GET without Accept-Encoding: zstd serves decompressed payload
	reqPlain := httptest.NewRequest(http.MethodGet, link, nil)
	recPlain := httptest.NewRecorder()
	router.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK || recPlain.Header().Get("Content-Encoding") != "" ||
		recPlain.Header().Get("Cache-Control") != "no-store" || recPlain.Header().Get("Vary") != "Accept-Encoding" ||
		!bytes.Equal(recPlain.Body.Bytes(), []byte("compressed-over-http")) {
		t.Fatalf("HTTP GET (plain) status=%d headers=%v body=%q", recPlain.Code, recPlain.Header(), recPlain.Body.String())
	}

	// GET with Accept-Encoding: zstd serves raw compressed payload
	reqZstd := httptest.NewRequest(http.MethodGet, link, nil)
	reqZstd.Header.Set("Accept-Encoding", "gzip, zstd")
	recZstd := httptest.NewRecorder()
	router.ServeHTTP(recZstd, reqZstd)
	if recZstd.Code != http.StatusOK || recZstd.Header().Get("Content-Encoding") != "zstd" ||
		recZstd.Header().Get("Cache-Control") != "no-store" || recZstd.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("HTTP GET (zstd) status=%d headers=%v", recZstd.Code, recZstd.Header())
	}
	decompressed, err := storage.DecompressZstd(recZstd.Body.Bytes())
	if err != nil || !bytes.Equal(decompressed, []byte("compressed-over-http")) {
		t.Fatalf("HTTP GET (zstd) body decompress mismatch: err=%v got=%q", err, string(decompressed))
	}

	upLink, err := client.GetUploadLink(ctx, "companies/100/upload.txt", 60, "text/plain")
	if err != nil || upLink != "/_storage/companies/100/upload.txt" {
		t.Fatalf("GetUploadLink = (%q, %v)", upLink, err)
	}
	putReq := httptest.NewRequest(http.MethodPut, upLink, strings.NewReader("uploaded-via-http"))
	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("HTTP PUT status=%d", putRec.Code)
	}
	readBack, _, err := client.ReadRawObject(ctx, "companies/100/upload.txt")
	if err != nil || string(readBack) != "uploaded-via-http" {
		t.Fatalf("ReadRawObject after HTTP PUT = (%q, %v)", string(readBack), err)
	}

	// Extensionless raw file key preserves PUT Content-Type on subsequent GET
	pdfLink, err := client.GetUploadLink(ctx, "companies/100/files/42", 60, "application/pdf")
	if err != nil || pdfLink != "/_storage/companies/100/files/42" {
		t.Fatalf("GetUploadLink(extensionless) = (%q, %v)", pdfLink, err)
	}
	pdfBytes := []byte("%PDF-1.4\n%fake-pdf")
	putPdfReq := httptest.NewRequest(http.MethodPut, pdfLink, bytes.NewReader(pdfBytes))
	putPdfReq.Header.Set("Content-Type", "application/pdf")
	putPdfRec := httptest.NewRecorder()
	router.ServeHTTP(putPdfRec, putPdfReq)
	if putPdfRec.Code != http.StatusOK {
		t.Fatalf("HTTP PUT(pdf) status=%d", putPdfRec.Code)
	}

	getPdfReq := httptest.NewRequest(http.MethodGet, pdfLink, nil)
	getPdfRec := httptest.NewRecorder()
	router.ServeHTTP(getPdfRec, getPdfReq)
	if getPdfRec.Code != http.StatusOK ||
		getPdfRec.Header().Get("Content-Type") != "application/pdf" ||
		!bytes.Equal(getPdfRec.Body.Bytes(), pdfBytes) {
		t.Fatalf("HTTP GET(extensionless pdf) status=%d ctype=%q body=%q", getPdfRec.Code, getPdfRec.Header().Get("Content-Type"), getPdfRec.Body.Bytes())
	}
}

func TestSQLiteStorageClient_SaveAsAndDynamicRoutes(t *testing.T) {
	setRegisteredRoutePrefix("")
	t.Cleanup(func() { setRegisteredRoutePrefix("") })

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source.kvittoburken")
	destDir := filepath.Join(dir, "copied")
	destPath := filepath.Join(destDir, "snapshot.kvittoburken")

	srcRaw, err := NewSQLiteStorageClient(map[string]string{config.EnvSQLiteStoragePath: srcPath})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient(src) failed: %v", err)
	}
	src := srcRaw.(*SQLiteStorageClient)
	t.Cleanup(func() { _ = src.Close() })

	if src.Path() != srcPath {
		t.Fatalf("Path() = %q, want %q", src.Path(), srcPath)
	}

	ctx := context.Background()
	if _, err := src.WriteObject(ctx, "companies/1/ledger.pb.zst", []byte("original-ledger")); err != nil {
		t.Fatalf("WriteObject failed: %v", err)
	}

	if err := src.SaveAs(ctx, destPath); err != nil {
		t.Fatalf("SaveAs failed: %v", err)
	}

	destRaw, err := NewSQLiteStorageClient(map[string]string{config.EnvSQLiteStoragePath: destPath})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient(dest) failed: %v", err)
	}
	dest := destRaw.(*SQLiteStorageClient)
	t.Cleanup(func() { _ = dest.Close() })

	// Mutate destination and confirm source remains untouched
	if _, err := dest.WriteObject(ctx, "companies/1/ledger.pb.zst", []byte("new-ledger")); err != nil {
		t.Fatalf("WriteObject(dest) failed: %v", err)
	}
	srcData, _, err := src.ReadObject(ctx, "companies/1/ledger.pb.zst")
	if err != nil || string(srcData) != "original-ledger" {
		t.Fatalf("expected source to stay untouched, got (%q, %v)", string(srcData), err)
	}

	// Dynamic routes follow the swapped active client
	active := src
	router := mux.NewRouter()
	if err := RegisterDynamicRoutes(router, func() *SQLiteStorageClient { return active }); err != nil {
		t.Fatalf("RegisterDynamicRoutes failed: %v", err)
	}

	if _, err := src.WriteRawObject(ctx, "plain.txt", []byte("from-src")); err != nil {
		t.Fatal(err)
	}
	if _, err := dest.WriteRawObject(ctx, "plain.txt", []byte("from-dest")); err != nil {
		t.Fatal(err)
	}

	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/_storage/plain.txt", nil))
	if rec1.Body.String() != "from-src" {
		t.Fatalf("expected from-src, got %q", rec1.Body.String())
	}

	active = dest
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/_storage/plain.txt", nil))
	if rec2.Body.String() != "from-dest" {
		t.Fatalf("expected from-dest after swap, got %q", rec2.Body.String())
	}

	// Verify only single file in destDir (no .tmp, -wal, or -shm)
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "snapshot.kvittoburken" {
		t.Fatalf("expected single snapshot file, got %+v", entries)
	}
}

func TestSQLiteStorageClient_ClosePath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pooled.db")
	ctx := context.Background()

	c1, err := NewSQLiteStorageClient(map[string]string{config.EnvSQLiteStoragePath: dbPath})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient(c1) failed: %v", err)
	}
	c2, err := NewSQLiteStorageClient(map[string]string{config.EnvSQLiteStoragePath: dbPath})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient(c2) failed: %v", err)
	}
	if _, err := c1.WriteRawObject(ctx, "hello.txt", []byte("world")); err != nil {
		t.Fatal(err)
	}

	// ClosePath releases the pooled *sql.DB regardless of outstanding client refs
	if err := ClosePath(dbPath); err != nil {
		t.Fatalf("ClosePath failed: %v", err)
	}
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("os.Remove after ClosePath failed: %v", err)
	}
	// Closing stale references before reopening remains safe
	_ = c1.(*SQLiteStorageClient).Close()

	// Reopening the path creates a fresh database cleanly
	c3, err := NewSQLiteStorageClient(map[string]string{config.EnvSQLiteStoragePath: dbPath})
	if err != nil {
		t.Fatalf("NewSQLiteStorageClient(c3) after ClosePath failed: %v", err)
	}
	t.Cleanup(func() { _ = c3.(*SQLiteStorageClient).Close() })

	// Closing a stale reference after reopening must not affect the new pool entry
	_ = c2.(*SQLiteStorageClient).Close()

	if _, _, err := c3.ReadRawObject(ctx, "hello.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist in reopened DB, got %v", err)
	}
	if _, err := c3.WriteRawObject(ctx, "reopened.txt", []byte("ok")); err != nil {
		t.Fatalf("WriteRawObject on reopened DB after stale close failed: %v", err)
	}
	data, _, err := c3.ReadRawObject(ctx, "reopened.txt")
	if err != nil || string(data) != "ok" {
		t.Fatalf("ReadRawObject on reopened DB = (%q, %v), want (\"ok\", nil)", string(data), err)
	}
}
