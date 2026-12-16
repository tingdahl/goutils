//go:build !exclude_local

package local

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	t.Setenv(EnvLocalStorageDir, "")
	if err := Init(); err == nil {
		t.Fatal("expected Init() error when LOCAL_STORAGE_DIR is unset")
	}

	dir := t.TempDir()
	t.Setenv(EnvLocalStorageDir, dir)
	t.Setenv("STORAGE_PROVIDER", DriverName)
	if err := storage.InitFromEnv(); err != nil {
		t.Fatalf("storage.InitFromEnv() failed: %v", err)
	}

	client, err := storage.NewStorageClient()
	if err != nil {
		t.Fatalf("storage.NewStorageClient() failed: %v", err)
	}
	if _, ok := client.(*LocalStorageClient); !ok {
		t.Fatalf("expected *LocalStorageClient, got %T", client)
	}
}

func TestLocalStorageClient_CRUDAndZstdPlainFiles(t *testing.T) {
	dir := t.TempDir()
	rawClient, err := NewLocalStorageClient(map[string]string{
		config.EnvLocalStorageDir: dir,
	})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	client := rawClient.(*LocalStorageClient)
	ctx := context.Background()

	// Missing object behavior
	rev, err := client.GetCurrentRevision(ctx, "missing/doc.pb.zst")
	if err != nil || rev != "" {
		t.Fatalf("GetCurrentRevision missing = (%q, %v), want (\"\", nil)", rev, err)
	}
	if _, _, err := client.ReadObject(ctx, "missing/doc.pb.zst"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadObject missing err = %v, want os.ErrNotExist", err)
	}

	// Write raw plain file and confirm unadorned bytes on disk
	plainPayload := []byte("%PDF-1.4\nplain raw file content")
	rawRev, err := client.WriteRawObject(ctx, "invoices/2026/inv-1.pdf", plainPayload)
	if err != nil {
		t.Fatalf("WriteRawObject failed: %v", err)
	}
	if rawRev != sha256Hex(plainPayload) {
		t.Errorf("rawRev = %q, want %q", rawRev, sha256Hex(plainPayload))
	}
	onDisk, err := os.ReadFile(filepath.Join(dir, "objects", "invoices", "2026", "inv-1.pdf"))
	if err != nil {
		t.Fatalf("reading direct disk file failed: %v", err)
	}
	if !bytes.Equal(onDisk, plainPayload) {
		t.Errorf("disk file was not plain unadorned bytes: got %q, want %q", onDisk, plainPayload)
	}

	gotRaw, gotRawRev, err := client.ReadRawObject(ctx, "invoices/2026/inv-1.pdf")
	if err != nil || !bytes.Equal(gotRaw, plainPayload) || gotRawRev != rawRev {
		t.Fatalf("ReadRawObject mismatch: got (%q, %q, %v)", gotRaw, gotRawRev, err)
	}

	// Write .zst object -> stored compressed on disk, decompressed on ReadObject
	zstInput := []byte(strings.Repeat("kvittoburken-zstd-payload-", 20))
	zstRev, err := client.WriteObject(ctx, "tenants/1/ledger.v1.pb.zst", zstInput)
	if err != nil {
		t.Fatalf("WriteObject(.zst) failed: %v", err)
	}

	diskZst, err := os.ReadFile(filepath.Join(dir, "objects", "tenants", "1", "ledger.v1.pb.zst"))
	if err != nil {
		t.Fatalf("failed to read .zst file on disk: %v", err)
	}
	if bytes.Equal(diskZst, zstInput) {
		t.Error("expected .zst file on disk to be zstd-compressed, got uncompressed bytes")
	}
	if zstRev != sha256Hex(diskZst) {
		t.Errorf("zstRev = %q, want sha256 of compressed file %q", zstRev, sha256Hex(diskZst))
	}

	gotZst, gotZstRev, err := client.ReadObject(ctx, "tenants/1/ledger.v1.pb.zst")
	if err != nil {
		t.Fatalf("ReadObject(.zst) failed: %v", err)
	}
	if !bytes.Equal(gotZst, zstInput) || gotZstRev != zstRev {
		t.Errorf("ReadObject(.zst) mismatch: rev=%q (want %q), len=%d", gotZstRev, zstRev, len(gotZst))
	}

	curRev, err := client.GetCurrentRevision(ctx, "tenants/1/ledger.v1.pb.zst")
	if err != nil || curRev != zstRev {
		t.Errorf("GetCurrentRevision = (%q, %v), want %q", curRev, err, zstRev)
	}

	// Corrupt .zst bytes on disk -> ReadObject must fail decompression
	if err := os.WriteFile(filepath.Join(dir, "objects", "tenants", "1", "ledger.v1.pb.zst"), []byte("corrupted"), 0600); err != nil {
		t.Fatalf("failed to corrupt file on disk: %v", err)
	}
	if _, _, err := client.ReadObject(ctx, "tenants/1/ledger.v1.pb.zst"); err == nil {
		t.Error("expected ReadObject to fail on corrupt zstd data")
	}

	// DeleteObject (and idempotent re-delete)
	if err := client.DeleteObject(ctx, "tenants/1/ledger.v1.pb.zst"); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
	if err := client.DeleteObject(ctx, "tenants/1/ledger.v1.pb.zst"); err != nil {
		t.Fatalf("idempotent DeleteObject failed: %v", err)
	}
	if rev, err := client.GetCurrentRevision(ctx, "tenants/1/ledger.v1.pb.zst"); err != nil || rev != "" {
		t.Errorf("expected empty rev after delete, got (%q, %v)", rev, err)
	}
}

func TestLocalStorageClient_ListObjectsAndPrefixes(t *testing.T) {
	dir := t.TempDir()
	client, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	ctx := context.Background()

	keys := []string{
		"tenants/1/files/1.pdf",
		"tenants/1/files/2.pdf",
		"tenants/1/ledger.v1.pb.zst",
		"tenants/2/ledger.v1.pb.zst",
		"global.json",
	}
	for _, k := range keys {
		if _, err := client.WriteRawObject(ctx, k, []byte("data-"+k)); err != nil {
			t.Fatalf("WriteRawObject(%q) failed: %v", k, err)
		}
	}

	objs, err := client.ListObjects(ctx, "tenants/1/")
	if err != nil {
		t.Fatalf("ListObjects failed: %v", err)
	}
	if len(objs) != 3 {
		t.Fatalf("ListObjects(tenants/1/) got %d items, want 3: %+v", len(objs), objs)
	}
	if objs[0].Key != "tenants/1/files/1.pdf" || objs[2].Key != "tenants/1/ledger.v1.pb.zst" {
		t.Errorf("unexpected ListObjects order/keys: %+v", objs)
	}

	allObjs, err := client.ListObjects(ctx, "")
	if err != nil {
		t.Fatalf("ListObjects(\"\") failed: %v", err)
	}
	if len(allObjs) != len(keys) {
		t.Fatalf("ListObjects(\"\") got %d items, want %d (must not leak .locks/.staging)", len(allObjs), len(keys))
	}

	prefixes, err := client.ListPrefixes(ctx, "tenants/", "/")
	if err != nil {
		t.Fatalf("ListPrefixes failed: %v", err)
	}
	wantPrefixes := []string{"tenants/1/", "tenants/2/"}
	if len(prefixes) != len(wantPrefixes) || prefixes[0] != wantPrefixes[0] || prefixes[1] != wantPrefixes[1] {
		t.Errorf("ListPrefixes = %v, want %v", prefixes, wantPrefixes)
	}
}

func TestLocalStorageClient_LinksAndOptionalHTTPRoutes(t *testing.T) {
	setRegisteredRoutePrefix("")
	t.Cleanup(func() { setRegisteredRoutePrefix("") })

	dir := t.TempDir()
	rawClient, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	client := rawClient.(*LocalStorageClient)
	ctx := context.Background()

	payload := []byte("hello link target")
	if _, err := client.WriteRawObject(ctx, "docs/hello world.txt", payload); err != nil {
		t.Fatalf("WriteRawObject failed: %v", err)
	}

	// Default mode: file:// URL pointing directly to disk file
	link, err := client.GetObjectLink(ctx, "docs/hello world.txt", 60, "")
	if err != nil {
		t.Fatalf("GetObjectLink failed: %v", err)
	}
	if !strings.HasPrefix(link, "file:///") {
		t.Fatalf("expected file:/// URL, got %q", link)
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", link, err)
	}
	if !strings.HasSuffix(parsed.Path, "/objects/docs/hello world.txt") {
		t.Errorf("unexpected file URL path: %q", parsed.Path)
	}

	upLink, err := client.GetUploadLink(ctx, "docs/new.txt", 60, "text/plain")
	if err != nil || !strings.HasPrefix(upLink, "file:///") {
		t.Errorf("GetUploadLink = (%q, %v), expected file:/// URL", upLink, err)
	}

	// Optional HTTP router mode
	router := mux.NewRouter()
	if err := RegisterRoutes(router, client); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	zstPayload := []byte("compressed via http")
	if _, err := client.WriteObject(ctx, "tenants/1/doc.pb.zst", zstPayload); err != nil {
		t.Fatalf("WriteObject failed: %v", err)
	}

	httpLink, err := client.GetObjectLink(ctx, "tenants/1/doc.pb.zst", 60, "")
	if err != nil {
		t.Fatalf("GetObjectLink (HTTP mode) failed: %v", err)
	}
	if httpLink != "/_storage/tenants/1/doc.pb.zst" {
		t.Errorf("httpLink = %q, want /_storage/tenants/1/doc.pb.zst", httpLink)
	}

	// GET without Accept-Encoding: zstd serves decompressed payload
	reqPlain := httptest.NewRequest(http.MethodGet, httpLink, nil)
	recPlain := httptest.NewRecorder()
	router.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("GET %s (plain) status = %d, want 200", httpLink, recPlain.Code)
	}
	if recPlain.Header().Get("Content-Encoding") != "" || recPlain.Header().Get("Cache-Control") != "no-store" || recPlain.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("unexpected headers (plain): %v", recPlain.Header())
	}
	if !bytes.Equal(recPlain.Body.Bytes(), zstPayload) {
		t.Errorf("HTTP GET (plain) body mismatch: got=%q want=%q", recPlain.Body.Bytes(), zstPayload)
	}

	// GET with Accept-Encoding: zstd serves raw compressed payload
	req := httptest.NewRequest(http.MethodGet, httpLink, nil)
	req.Header.Set("Accept-Encoding", "gzip, zstd")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", httpLink, rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "zstd" || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("unexpected headers (zstd): %v", rec.Header())
	}
	decompressed, err := storage.DecompressZstd(rec.Body.Bytes())
	if err != nil || !bytes.Equal(decompressed, zstPayload) {
		t.Errorf("HTTP GET body mismatch: err=%v, got=%q", err, decompressed)
	}

	// PUT upload via registered route
	putLink, err := client.GetUploadLink(ctx, "uploads/item.txt", 60, "text/plain")
	if err != nil {
		t.Fatalf("GetUploadLink (HTTP mode) failed: %v", err)
	}
	putReq := httptest.NewRequest(http.MethodPut, putLink, strings.NewReader("uploaded via put"))
	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT %s status = %d, want 200", putLink, putRec.Code)
	}
	gotPut, _, err := client.ReadRawObject(ctx, "uploads/item.txt")
	if err != nil || string(gotPut) != "uploaded via put" {
		t.Errorf("ReadRawObject after PUT = (%q, %v)", gotPut, err)
	}
}

func TestLocalStorageClient_KeyValidationAndMaxSize(t *testing.T) {
	dir := t.TempDir()
	rawClient, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	client := rawClient.(*LocalStorageClient)
	ctx := context.Background()

	invalidKeys := []string{
		"",
		"/leading.txt",
		"trailing/",
		"../escape.txt",
		"a/../../escape.txt",
		"a/./b.txt",
		"a//b.txt",
		"back\\slash.txt",
		"null\x00byte.txt",
		"col:on.txt",
		"star*.txt",
		"dot.",
		"space ",
		"CON",
		"dir/NUL.txt",
		"com1.log",
	}
	for _, k := range invalidKeys {
		if _, err := client.WriteRawObject(ctx, k, []byte("x")); !errors.Is(err, ErrInvalidObjectKey) {
			t.Errorf("WriteRawObject(%q) err = %v, want ErrInvalidObjectKey", k, err)
		}
		if _, _, err := client.ReadRawObject(ctx, k); !errors.Is(err, ErrInvalidObjectKey) {
			t.Errorf("ReadRawObject(%q) err = %v, want ErrInvalidObjectKey", k, err)
		}
		if _, err := client.GetCurrentRevision(ctx, k); !errors.Is(err, ErrInvalidObjectKey) {
			t.Errorf("GetCurrentRevision(%q) err = %v, want ErrInvalidObjectKey", k, err)
		}
	}

	// Enforce maxRead limit without allocating 100 MB
	client.maxRead = 16
	if _, err := client.WriteRawObject(ctx, "big.bin", bytes.Repeat([]byte("A"), 32)); err != nil {
		t.Fatalf("WriteRawObject failed: %v", err)
	}
	if _, _, err := client.ReadRawObject(ctx, "big.bin"); !errors.Is(err, ErrObjectTooLarge) {
		t.Errorf("ReadRawObject over maxRead err = %v, want ErrObjectTooLarge", err)
	}

	// Keep unused io import guard happy if needed
	_ = io.EOF
}
