//go:build !exclude_local

package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tingdahl/goutils/storage"
	"github.com/tingdahl/goutils/storage/docstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type faultFSOps struct {
	realFSOps
	mu              sync.Mutex
	failAfterBytes  int
	failSync        bool
	failClose       bool
	failRename      bool
	events          []string
	onWriteTempHook func(path string)
}

func (f *faultFSOps) record(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *faultFSOps) OpenTemp(path string) (*os.File, error) {
	f.record("open_tmp")
	return f.realFSOps.OpenTemp(path)
}

func (f *faultFSOps) WriteTemp(file *os.File, data []byte) (int, error) {
	f.record("write_tmp")
	if f.onWriteTempHook != nil {
		f.onWriteTempHook(file.Name())
	}
	if f.failAfterBytes > 0 && len(data) > f.failAfterBytes {
		n, _ := f.realFSOps.WriteTemp(file, data[:f.failAfterBytes])
		return n, errors.New("simulated ENOSPC mid-write")
	}
	return f.realFSOps.WriteTemp(file, data)
}

func (f *faultFSOps) SyncFile(file *os.File) error {
	f.record("sync_tmp")
	if f.failSync {
		return errors.New("simulated EIO on fsync")
	}
	return f.realFSOps.SyncFile(file)
}

func (f *faultFSOps) CloseFile(file *os.File) error {
	f.record("close_tmp")
	err := f.realFSOps.CloseFile(file)
	if f.failClose {
		return errors.New("simulated EIO on close")
	}
	return err
}

func (f *faultFSOps) DurableRename(src, dst string) error {
	f.record("durable_rename")
	if f.failRename {
		return errors.New("simulated EIO on rename")
	}
	return f.realFSOps.DurableRename(src, dst)
}

func (f *faultFSOps) SyncDir(dir string) error {
	f.record("sync_dir")
	return f.realFSOps.SyncDir(dir)
}

func (f *faultFSOps) Remove(path string) error {
	f.record("remove")
	return f.realFSOps.Remove(path)
}

func assertStagingEmpty(t *testing.T, baseDir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(baseDir, stagingSubdir))
	if err != nil {
		t.Fatalf("ReadDir(.staging) failed: %v", err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected .staging to be empty, found %v", names)
	}
}

func TestACID_Atomicity_FaultInjection(t *testing.T) {
	ctx := context.Background()
	initialPayload := []byte("v1-committed-state-0123456789")
	newPayload := []byte("v2-aborted-payload-abcdefghijklmnopqrstuvwxyz")

	cases := []struct {
		name      string
		setupFS   func() *faultFSOps
		cancelCtx bool
	}{
		{
			name: "partial write ENOSPC",
			setupFS: func() *faultFSOps {
				return &faultFSOps{failAfterBytes: 10}
			},
		},
		{
			name: "fsync failure",
			setupFS: func() *faultFSOps {
				return &faultFSOps{failSync: true}
			},
		},
		{
			name: "close failure",
			setupFS: func() *faultFSOps {
				return &faultFSOps{failClose: true}
			},
		},
		{
			name: "rename failure",
			setupFS: func() *faultFSOps {
				return &faultFSOps{failRename: true}
			},
		},
		{
			name:      "context cancelled",
			setupFS:   func() *faultFSOps { return &faultFSOps{} },
			cancelCtx: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fsMock := tc.setupFS()

			// 1. Failure while creating a new object -> must remain absent
			clientCreate, err := newLocalStorageClient(map[string]string{EnvLocalStorageDir: dir}, fsMock)
			if err != nil {
				t.Fatalf("newLocalStorageClient failed: %v", err)
			}

			callCtx := ctx
			if tc.cancelCtx {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithCancel(ctx)
				cancel()
			}

			if _, err := clientCreate.WriteObjectIfRevisionMatch(callCtx, "create.bin", newPayload, ""); err == nil {
				t.Fatal("expected write failure when creating object")
			}
			if rev, err := clientCreate.GetCurrentRevision(ctx, "create.bin"); err != nil || rev != "" {
				t.Errorf("aborted create left object behind: rev=%q, err=%v", rev, err)
			}
			if objs, err := clientCreate.ListObjects(ctx, ""); err != nil || len(objs) != 0 {
				t.Errorf("ListObjects after aborted create = (%+v, %v), want empty", objs, err)
			}
			assertStagingEmpty(t, dir)

			// 2. Failure while updating an existing object -> old version must remain intact
			realClient, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
			if err != nil {
				t.Fatalf("NewLocalStorageClient failed: %v", err)
			}
			origRev, err := realClient.WriteRawObject(ctx, "existing.bin", initialPayload)
			if err != nil {
				t.Fatalf("WriteRawObject failed: %v", err)
			}

			fsMock2 := tc.setupFS()
			clientUpdate, err := newLocalStorageClient(map[string]string{EnvLocalStorageDir: dir}, fsMock2)
			if err != nil {
				t.Fatalf("newLocalStorageClient failed: %v", err)
			}
			if _, err := clientUpdate.WriteObjectIfRevisionMatch(callCtx, "existing.bin", newPayload, origRev); err == nil {
				t.Fatal("expected write failure when updating existing object")
			}

			got, gotRev, err := realClient.ReadRawObject(ctx, "existing.bin")
			if err != nil {
				t.Fatalf("ReadRawObject after aborted update failed: %v", err)
			}
			if !bytes.Equal(got, initialPayload) || gotRev != origRev {
				t.Errorf("aborted update corrupted committed data: got (%q, %q), want (%q, %q)", got, gotRev, initialPayload, origRev)
			}
			assertStagingEmpty(t, dir)
		})
	}
}

func TestACID_StartupSweepSafety_InProcessAndMultiProcess(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// Seed an unlocked orphan .tmp file (simulating a crashed prior process)
	orphanKeyHash := hashObjectKey("crashed/orphan.txt")
	orphanTmpPath := filepath.Join(dir, stagingSubdir, orphanKeyHash+".tmp")
	activeKey := "live/active.txt"
	activeKeyHash := hashObjectKey(activeKey)
	activeTmpPath := filepath.Join(dir, stagingSubdir, activeKeyHash+".tmp")

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var hookOnce sync.Once

	hookFS := &faultFSOps{
		onWriteTempHook: func(path string) {
			hookOnce.Do(func() {
				close(entered)
				<-proceed
			})
		},
	}

	activeClient, err := newLocalStorageClient(map[string]string{EnvLocalStorageDir: dir}, hookFS)
	if err != nil {
		t.Fatalf("newLocalStorageClient failed: %v", err)
	}

	if err := os.WriteFile(orphanTmpPath, []byte("orphan-garbage"), 0600); err != nil {
		t.Fatalf("failed creating orphan tmp: %v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		_, wErr := activeClient.WriteRawObject(ctx, activeKey, []byte("active-payload"))
		writeDone <- wErr
	}()

	<-entered

	// Verify active tmp exists while writer is paused under EX lock
	if _, err := os.Stat(activeTmpPath); err != nil {
		t.Fatalf("expected active tmp %s to exist mid-write: %v", activeTmpPath, err)
	}

	// 1. In-process startup sweep must remove orphan, but leave active tmp untouched
	if _, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir}); err != nil {
		t.Fatalf("concurrent NewLocalStorageClient failed: %v", err)
	}
	if _, err := os.Stat(orphanTmpPath); !os.IsNotExist(err) {
		t.Errorf("expected unlocked orphan tmp to be swept, stat err = %v", err)
	}
	if _, err := os.Stat(activeTmpPath); err != nil {
		t.Errorf("in-process startup deleted live writer's tmp file: %v", err)
	}

	// 2. Child OS process startup sweep must also leave active tmp untouched
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperStartupSweep$")
	cmd.Env = append(os.Environ(),
		"LOCAL_TEST_HELPER=1",
		EnvLocalStorageDir+"="+dir,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child startup sweep failed: %v\noutput: %s", err, string(out))
	}
	if _, err := os.Stat(activeTmpPath); err != nil {
		t.Errorf("child-process startup deleted live writer's tmp file: %v", err)
	}

	// Unblock writer and verify clean commit
	close(proceed)
	if err := <-writeDone; err != nil {
		t.Fatalf("active writer failed after startup sweeps: %v", err)
	}

	got, _, err := activeClient.ReadRawObject(ctx, activeKey)
	if err != nil || string(got) != "active-payload" {
		t.Errorf("ReadRawObject after unblocking = (%q, %v), want active-payload", got, err)
	}
	assertStagingEmpty(t, dir)
}

func TestHelperStartupSweep(t *testing.T) {
	if os.Getenv("LOCAL_TEST_HELPER") != "1" {
		return
	}
	if _, err := NewLocalStorageClient(nil); err != nil {
		t.Fatalf("helper NewLocalStorageClient failed: %v", err)
	}
}

func TestACID_Isolation_InProcessCASHammer(t *testing.T) {
	dir := t.TempDir()
	client, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	ctx := context.Background()

	// 1. Raw WriteObjectIfRevisionMatch 50x20 = 1000 increments
	const workers = 50
	const iters = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for g := 0; g < workers; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				for {
					data, rev, rErr := client.ReadRawObject(ctx, "cas-counter.txt")
					var cur int64
					if rErr != nil {
						if !errors.Is(rErr, os.ErrNotExist) {
							t.Errorf("unexpected ReadRawObject error: %v", rErr)
							return
						}
						rev = ""
					} else {
						cur, _ = strconv.ParseInt(string(data), 10, 64)
					}
					next := []byte(strconv.FormatInt(cur+1, 10))
					_, wErr := client.WriteObjectIfRevisionMatch(ctx, "cas-counter.txt", next, rev)
					if wErr == nil {
						break
					}
					if !errors.Is(wErr, storage.RevisionWriteError) {
						t.Errorf("unexpected WriteObjectIfRevisionMatch error: %v", wErr)
						return
					}
				}
			}
		}()
	}
	wg.Wait()

	finalBytes, _, err := client.ReadRawObject(ctx, "cas-counter.txt")
	if err != nil {
		t.Fatalf("ReadRawObject final failed: %v", err)
	}
	if string(finalBytes) != strconv.Itoa(workers*iters) {
		t.Fatalf("raw CAS lost updates: got %s, want %d", string(finalBytes), workers*iters)
	}

	// 2. docstore.Document.Update 50x20 = 1000 increments over .pb.zst
	var docWG sync.WaitGroup
	docWG.Add(workers)
	for g := 0; g < workers; g++ {
		go func() {
			defer docWG.Done()
			val := &wrapperspb.Int64Value{}
			doc := docstore.Document{
				Storage:    client,
				ObjectName: "doc-counter.v1.pb.zst",
				ProtoMsg:   val,
				Client:     &int64DocClient{val: val},
			}
			for i := 0; i < iters; i++ {
				if err := doc.Update(ctx, func(m proto.Message) error {
					m.(*wrapperspb.Int64Value).Value++
					return nil
				}); err != nil {
					t.Errorf("doc.Update failed: %v", err)
					return
				}
			}
		}()
	}
	docWG.Wait()

	verifyVal := &wrapperspb.Int64Value{}
	verifyDoc := docstore.Document{
		Storage:    client,
		ObjectName: "doc-counter.v1.pb.zst",
		ProtoMsg:   verifyVal,
		Client:     &int64DocClient{val: verifyVal},
	}
	if err := verifyDoc.DoLoad(); err != nil {
		t.Fatalf("verifyDoc.DoLoad failed: %v", err)
	}
	if verifyVal.Value != workers*iters {
		t.Fatalf("docstore CAS lost updates: got %d, want %d", verifyVal.Value, workers*iters)
	}

	// 3. Create-once (revision == "") contention: exactly 1 of 50 must succeed
	var createSuccess atomic.Int32
	var createConflict atomic.Int32
	var createWG sync.WaitGroup
	start := make(chan struct{})
	createWG.Add(workers)
	for g := 0; g < workers; g++ {
		go func(id int) {
			defer createWG.Done()
			<-start
			_, err := client.WriteObjectIfRevisionMatch(ctx, "create-once.txt", []byte(fmt.Sprintf("winner-%d", id)), "")
			if err == nil {
				createSuccess.Add(1)
			} else if errors.Is(err, storage.RevisionWriteError) {
				createConflict.Add(1)
			} else {
				t.Errorf("unexpected create-once error: %v", err)
			}
		}(g)
	}
	close(start)
	createWG.Wait()

	if createSuccess.Load() != 1 || createConflict.Load() != workers-1 {
		t.Fatalf("create-once contention failed: successes=%d, conflicts=%d", createSuccess.Load(), createConflict.Load())
	}
}

type int64DocClient struct {
	val *wrapperspb.Int64Value
}

func (c *int64DocClient) ReadFromProto(data []byte) error {
	proto.Reset(c.val)
	if data == nil {
		return nil
	}
	return proto.Unmarshal(data, c.val)
}

func (c *int64DocClient) GetSchemaMinorVersion() int32 { return 0 }
func (c *int64DocClient) StampVersion(msg proto.Message, schemaMinor int32, commit string) {
}

func TestACID_Isolation_MultiProcessCASHammer(t *testing.T) {
	dir := t.TempDir()
	const procs = 6
	const iters = 25
	const key = "multiprocess-counter.txt"

	var wg sync.WaitGroup
	errs := make(chan error, procs)
	wg.Add(procs)
	for p := 0; p < procs; p++ {
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperMultiProcessCAS$")
			cmd.Env = append(os.Environ(),
				"LOCAL_TEST_HELPER=1",
				EnvLocalStorageDir+"="+dir,
				"LOCAL_TEST_KEY="+key,
				"LOCAL_TEST_ITERS="+strconv.Itoa(iters),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("child failed: %v\n%s", err, string(out))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	client, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	data, _, err := client.ReadRawObject(context.Background(), key)
	if err != nil {
		t.Fatalf("ReadRawObject failed: %v", err)
	}
	if string(data) != strconv.Itoa(procs*iters) {
		t.Fatalf("multi-process CAS lost updates: got %q, want %d", string(data), procs*iters)
	}
}

func TestHelperMultiProcessCAS(t *testing.T) {
	if os.Getenv("LOCAL_TEST_HELPER") != "1" {
		return
	}
	client, err := NewLocalStorageClient(nil)
	if err != nil {
		t.Fatalf("helper NewLocalStorageClient failed: %v", err)
	}
	key := os.Getenv("LOCAL_TEST_KEY")
	iters, err := strconv.Atoi(os.Getenv("LOCAL_TEST_ITERS"))
	if err != nil {
		t.Fatalf("invalid LOCAL_TEST_ITERS: %v", err)
	}
	ctx := context.Background()

	for i := 0; i < iters; i++ {
		for {
			data, rev, rErr := client.ReadRawObject(ctx, key)
			var cur int64
			if rErr != nil {
				if !errors.Is(rErr, os.ErrNotExist) {
					t.Fatalf("helper ReadRawObject failed: %v", rErr)
				}
				rev = ""
			} else {
				cur, err = strconv.ParseInt(string(data), 10, 64)
				if err != nil {
					t.Fatalf("helper ParseInt failed: %v (data=%q)", err, string(data))
				}
			}
			next := []byte(strconv.FormatInt(cur+1, 10))
			_, wErr := client.WriteObjectIfRevisionMatch(ctx, key, next, rev)
			if wErr == nil {
				break
			}
			if !errors.Is(wErr, storage.RevisionWriteError) {
				t.Fatalf("helper WriteObjectIfRevisionMatch failed: %v", wErr)
			}
		}
	}
}

func TestACID_Isolation_ConcurrentReaderWriterDeleterSnapshot(t *testing.T) {
	dir := t.TempDir()
	client, err := NewLocalStorageClient(map[string]string{EnvLocalStorageDir: dir})
	if err != nil {
		t.Fatalf("NewLocalStorageClient failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()

	const payloadSize = 128 * 1024
	const key = "snapshot-consistency.bin"

	var wg sync.WaitGroup
	// 2 writers + periodic deleter
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var iter byte
			for ctx.Err() == nil {
				iter++
				b := bytes.Repeat([]byte{byte(id*64) ^ iter}, payloadSize)
				if _, err := client.WriteRawObject(ctx, key, b); err != nil && ctx.Err() == nil {
					t.Errorf("WriteRawObject error: %v", err)
					return
				}
				if iter%7 == 0 {
					if err := client.DeleteObject(ctx, key); err != nil && ctx.Err() == nil {
						t.Errorf("DeleteObject error: %v", err)
						return
					}
				}
			}
		}(w)
	}

	// 4 concurrent readers checking zero torn reads and exact SHA-256 consistency
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				data, rev, err := client.ReadRawObject(ctx, key)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
						continue
					}
					t.Errorf("unexpected ReadRawObject error: %v", err)
					return
				}
				if len(data) != payloadSize {
					t.Errorf("torn read length = %d, want %d", len(data), payloadSize)
					return
				}
				first := data[0]
				for idx := 1; idx < len(data); idx++ {
					if data[idx] != first {
						t.Errorf("torn read detected at byte %d: got %d, want %d", idx, data[idx], first)
						return
					}
				}
				if rev != sha256Hex(data) {
					t.Errorf("revision/data mismatch: rev=%q, sha256=%q", rev, sha256Hex(data))
					return
				}
			}
		}()
	}

	wg.Wait()
}

func TestACID_Durability_FsyncBarrierOrdering(t *testing.T) {
	dir := t.TempDir()
	rec := &faultFSOps{}
	client, err := newLocalStorageClient(map[string]string{EnvLocalStorageDir: dir}, rec)
	if err != nil {
		t.Fatalf("newLocalStorageClient failed: %v", err)
	}
	ctx := context.Background()

	// Clear events from init
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()

	rev, err := client.WriteObject(ctx, "durability/nested/item.bin", []byte("durable-1"))
	if err != nil {
		t.Fatalf("WriteObject failed: %v", err)
	}

	rec.mu.Lock()
	writeEvents := append([]string(nil), rec.events...)
	rec.events = nil
	rec.mu.Unlock()

	assertSubsequence(t, writeEvents, []string{
		"open_tmp",
		"write_tmp",
		"sync_tmp",
		"close_tmp",
		"durable_rename",
		"sync_dir",
	})

	if _, err := client.WriteObjectIfRevisionMatch(ctx, "durability/nested/item.bin", []byte("durable-2"), rev); err != nil {
		t.Fatalf("WriteObjectIfRevisionMatch failed: %v", err)
	}
	rec.mu.Lock()
	casEvents := append([]string(nil), rec.events...)
	rec.events = nil
	rec.mu.Unlock()

	assertSubsequence(t, casEvents, []string{
		"open_tmp",
		"write_tmp",
		"sync_tmp",
		"close_tmp",
		"durable_rename",
		"sync_dir",
	})

	if err := client.DeleteObject(ctx, "durability/nested/item.bin"); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
	rec.mu.Lock()
	delEvents := append([]string(nil), rec.events...)
	rec.mu.Unlock()

	assertSubsequence(t, delEvents, []string{
		"remove",
		"sync_dir",
	})
}

func assertSubsequence(t *testing.T, events, wantOrder []string) {
	t.Helper()
	idx := 0
	for _, ev := range events {
		if idx < len(wantOrder) && ev == wantOrder[idx] {
			idx++
		}
	}
	if idx != len(wantOrder) {
		t.Fatalf("events %v did not follow required barrier order %v (matched up to index %d)", events, wantOrder, idx)
	}
}
