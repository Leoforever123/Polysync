package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"polysync/internal/model"
	"polysync/internal/protocol"
	"polysync/internal/store"
	"polysync/internal/syncer"
)

func basicServiceBenchmark(b *testing.B) *Service {
	b.Helper()
	st, err := store.Open(b.TempDir(), "127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	s := NewWithOptions(st, Options{DisableAutoSync: true, DisableDiscovery: true})
	b.Cleanup(s.Stop)
	return s
}

func BenchmarkScan500Files(b *testing.B) {
	root := b.TempDir()
	payload := bytes.Repeat([]byte("polysync-bench-line\n"), 200) // ~4 KiB
	for i := range 500 {
		dir := filepath.Join(root, fmt.Sprintf("dir-%02d", i%10))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%04d.txt", i)), payload, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		entries, err := syncer.Scan(b.Context(), root)
		if err != nil || len(entries) != 500 {
			b.Fatalf("scan err=%v len=%d", err, len(entries))
		}
	}
}

func BenchmarkNoChangeGroupSync200Files(b *testing.B) {
	makeNode := func(name string) (*Service, string, string) {
		st, err := store.Open(b.TempDir(), "127.0.0.1:0", "127.0.0.1:0")
		if err != nil {
			b.Fatal(err)
		}
		_ = st.SetDeviceName(name)
		s := NewWithOptions(st, Options{DisableAutoSync: true, DisableDiscovery: true})
		if err := s.Start(b.Context()); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(s.Stop)
		return s, b.TempDir(), st.Config().DeviceID
	}
	aSvc, aDir, aID := makeNode("A")
	bSvc, bDir, bID := makeNode("B")
	for _, pair := range []struct {
		local, remote *Service
	}{{aSvc, bSvc}, {bSvc, aSvc}} {
		rc := pair.remote.store.Config()
		if err := pair.local.store.SavePairedDevice(model.PairedDevice{
			ID:        rc.DeviceID,
			Name:      rc.DeviceName,
			PublicKey: rc.IdentityPublicKey,
			Addresses: []string{fmt.Sprintf("127.0.0.1:%d", pair.remote.ListenPort())},
		}); err != nil {
			b.Fatal(err)
		}
	}
	payload := bytes.Repeat([]byte("steady-state-content-1234567890\n"), 128) // 4 KiB
	for i := range 200 {
		sub := filepath.Join(aDir, fmt.Sprintf("sub-%02d", i%8))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("item-%03d.txt", i)), payload, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	share, err := aSvc.inviteGroup(b.Context(), model.Share{Name: "bench", Path: aDir, IntervalSeconds: 30}, memberInput{DeviceID: bID, Role: model.RoleCollaborator}, true)
	if err != nil {
		b.Fatal(err)
	}
	invs := bSvc.ShareInvitations()
	if len(invs) != 1 {
		b.Fatalf("invitations=%d (%s)", len(invs), aID)
	}
	if _, err := bSvc.AcceptShareInvitation(b.Context(), invs[0].ID, bDir, false, 30); err != nil {
		b.Fatal(err)
	}
	// Wait for initial async sync after accept to settle before starting benchmark.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bSvc.Statuses()[share.ID].State == "synced" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := aSvc.SyncShare(b.Context(), share.ID, true); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := aSvc.SyncShare(b.Context(), share.ID, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHandleStatusWith100Conflicts(b *testing.B) {
	s := basicServiceBenchmark(b)
	for i := range 100 {
		status := "resolved"
		if i < 5 {
			status = "pending"
		}
		err := s.store.SaveConflict(model.Conflict{
			ID:           fmt.Sprintf("conflict-%03d", i),
			ShareID:      "share-1",
			Path:         fmt.Sprintf("docs/note-%03d.md", i),
			Kind:         "modify-modify",
			LocalDevice:  "Desktop",
			RemoteDevice: "Laptop",
			Status:       status,
			CreatedAt:    time.Now(),
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	handler := s.Handler()
	b.Run("Full200", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})
	b.Run("ConditionalPoll", func(b *testing.B) {
		first := httptest.NewRecorder()
		handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		etag := first.Header().Get("ETag")
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK && rec.Code != http.StatusNotModified {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})
}

func BenchmarkTransferList200Tasks(b *testing.B) {
	s := basicServiceBenchmark(b)
	baseDir := b.TempDir()
	payload := []byte("received-file-payload")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	for i := range 200 {
		taskDir := filepath.Join(baseDir, fmt.Sprintf("polysync-task-%04d", i))
		if err := os.MkdirAll(taskDir, 0o700); err != nil {
			b.Fatal(err)
		}
		files := make([]TransferFile, 4)
		for j := range 4 {
			blob := fmt.Sprintf("%03d-doc-%d.txt", j, j)
			if err := os.WriteFile(filepath.Join(taskDir, blob), payload, 0o600); err != nil {
				b.Fatal(err)
			}
			files[j] = TransferFile{Name: fmt.Sprintf("doc-%d.txt", j), Size: int64(len(payload)), Hash: digest, Blob: blob, State: "complete"}
		}
		id := fmt.Sprintf("task-%04d", i)
		s.transfers.tasks[id] = &TransferTask{
			ID:         id,
			PeerID:     "peer",
			PeerName:   "Laptop",
			Direction:  "receive",
			State:      "complete",
			Files:      files,
			Total:      int64(4 * len(payload)),
			Done:       int64(4 * len(payload)),
			Created:    time.Now().Add(time.Duration(i) * time.Second),
			Updated:    time.Now(),
			StorageDir: taskDir,
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		list := s.transfers.List()
		if len(list) != 200 {
			b.Fatalf("len=%d", len(list))
		}
	}
}

func BenchmarkRetryTransfer4MiB(b *testing.B) {
	stA, err := store.Open(b.TempDir(), "127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	stB, err := store.Open(b.TempDir(), "127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	a := NewWithOptions(stA, Options{DisableAutoSync: true, DisableDiscovery: true})
	receiver := NewWithOptions(stB, Options{DisableAutoSync: true, DisableDiscovery: true})
	if err := a.Start(b.Context()); err != nil {
		b.Fatal(err)
	}
	if err := receiver.Start(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(a.Stop)
	b.Cleanup(receiver.Stop)
	for _, pair := range []struct{ l, r *Service }{{a, receiver}, {receiver, a}} {
		rc := pair.r.store.Config()
		if err := pair.l.store.SavePairedDevice(model.PairedDevice{
			ID: rc.DeviceID, Name: rc.DeviceName, PublicKey: rc.IdentityPublicKey,
			Addresses: []string{fmt.Sprintf("127.0.0.1:%d", pair.r.ListenPort())},
		}); err != nil {
			b.Fatal(err)
		}
	}
	cfg := receiver.transfers.Settings()
	cfg.AutoReceive = false
	if err := receiver.SetTransferSettings(cfg); err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("0123456789abcdef"), 256*1024) // 4 MiB
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "bundle.bin")
	if err != nil {
		b.Fatal(err)
	}
	_, _ = part.Write(payload)
	_ = mw.Close()
	seed, err := a.CreateTransfer(receiver.store.Config().DeviceID, []TransferFile{{Name: "bundle.bin", Size: int64(len(payload))}})
	if err != nil {
		b.Fatal(err)
	}
	if err := a.UploadTransfer(context.Background(), seed.ID, multipart.NewReader(bytes.NewReader(buf.Bytes()), mw.Boundary()), nil); err != nil {
		b.Fatal(err)
	}
	waitBenchTransfer := func(id string) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			t, err := a.transfers.Task(id)
			if err == nil && !transferActive(t.State) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		b.Fatal("transfer timeout")
	}
	waitBenchTransfer(seed.ID)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		next, err := a.RetryTransfer(seed.ID)
		if err != nil {
			b.Fatal(err)
		}
		waitBenchTransfer(next.ID)
		_ = a.transfers.Remove(next.ID, true)
	}
}

func BenchmarkConflictByIDWith200Conflicts(b *testing.B) {
	s := basicServiceBenchmark(b)
	for i := range 200 {
		if err := s.store.SaveConflict(model.Conflict{
			ID:        fmt.Sprintf("conflict-%03d", i),
			ShareID:   fmt.Sprintf("share-%02d", i%10),
			Path:      fmt.Sprintf("notes/item-%03d.md", i),
			Kind:      "modify-modify",
			Status:    "pending",
			CreatedAt: time.Now(),
		}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c, ok, err := s.store.Conflict("conflict-173")
		if err != nil || !ok || c.ID != "conflict-173" {
			b.Fatalf("ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkDefaultMerge5000LinesLocalizedEdits(b *testing.B) {
	var baseBuf, localBuf, remoteBuf strings.Builder
	for i := range 5000 {
		line := fmt.Sprintf("line-%04d: shared baseline paragraph text\n", i)
		baseBuf.WriteString(line)
		if i == 25 {
			localBuf.WriteString("line-0025: local edit\n")
		} else {
			localBuf.WriteString(line)
		}
		if i == 4975 {
			remoteBuf.WriteString("line-4975: remote edit\n")
		} else {
			remoteBuf.WriteString(line)
		}
	}
	base, local, remote := baseBuf.String(), localBuf.String(), remoteBuf.String()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out := defaultMerge(base, local, remote, "A", "B")
		if len(out) == 0 {
			b.Fatal("empty merge")
		}
	}
}

func BenchmarkFramerCopyTo1MiB(b *testing.B) {
	payload := bytes.Repeat([]byte("abcdefgh"), 128*1024) // 1 MiB
	var stream bytes.Buffer
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for b.Loop() {
		stream.Reset()
		stream.Write(payload)
		f := protocol.NewFramer(&stream)
		if err := f.CopyTo(io.Discard, int64(len(payload))); err != nil {
			b.Fatal(err)
		}
	}
}
