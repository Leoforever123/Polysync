package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"polysync/internal/model"
	"polysync/internal/protocol"
)

func TestGroupSyncRefreshesLastSeenAndLogsActivity(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	writeTestFile(t, a.dir, "hello.txt", "initial content")
	id := groupLink(t, "", a, b, model.RoleCollaborator, false)

	// Rewind LastSeen beyond the 90s online threshold on both sides.
	stale := time.Now().Add(-5 * time.Minute)
	for _, pair := range []struct {
		node *groupTestNode
		peer string
	}{{a, b.id}, {b, a.id}} {
		dev, ok := pair.node.s.store.PairedDevice(pair.peer)
		if !ok {
			t.Fatalf("missing paired device %s", pair.peer)
		}
		dev.LastSeen = stale
		if err := pair.node.s.store.SavePairedDevice(dev); err != nil {
			t.Fatal(err)
		}
	}

	writeTestFile(t, a.dir, "update.txt", "new change")
	if err := a.s.SyncShare(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	verifyGroupApplied(t, b, id)

	for _, check := range []struct {
		name string
		node *groupTestNode
		peer string
	}{{"A", a, b.id}, {"B", b, a.id}} {
		dev, ok := check.node.s.store.PairedDevice(check.peer)
		if !ok {
			t.Fatalf("%s missing peer", check.name)
		}
		if !dev.LastSeen.After(stale.Add(time.Minute)) {
			t.Fatalf("%s did not refresh LastSeen after group sync: %v", check.name, dev.LastSeen)
		}
		res := httptest.NewRecorder()
		check.node.s.Handler().ServeHTTP(res, httptest.NewRequest("GET", "/api/status", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("%s status code %d", check.name, res.Code)
		}
		var payload struct {
			PairedDevices []struct {
				ID     string `json:"id"`
				Online bool   `json:"online"`
			} `json:"pairedDevices"`
			Activities []model.Activity `json:"activities"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		foundOnline := false
		for _, d := range payload.PairedDevices {
			if d.ID == check.peer && d.Online {
				foundOnline = true
			}
		}
		if !foundOnline {
			t.Fatalf("%s did not report peer online after group sync: %+v", check.name, payload.PairedDevices)
		}
		foundSyncLog := false
		for _, act := range payload.Activities {
			if act.ShareID == id && act.Level == "success" && strings.Contains(act.Message, "同步") {
				foundSyncLog = true
				break
			}
		}
		if !foundSyncLog {
			t.Fatalf("%s missing group sync activity log: %+v", check.name, payload.Activities)
		}
	}
}

func TestUpdateShareAppliesMemberAddressesAndTransferFallback(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	writeTestFile(t, a.dir, "doc.txt", "v1")
	id := groupLink(t, "", a, b, model.RoleCollaborator, false)
	realAddr := fmt.Sprintf("127.0.0.1:%d", b.s.ListenPort())

	// Corrupt stored member & paired device addresses so dialing fails.
	sh, _ := a.s.store.Share(id)
	sh.PeerAddress = "127.0.0.1:1"
	sh.Members[0].Address = "127.0.0.1:1"
	if err := a.s.store.UpdateShare(sh); err != nil {
		t.Fatal(err)
	}
	dev, _ := a.s.store.PairedDevice(b.id)
	dev.Addresses = []string{"127.0.0.1:1"}
	if err := a.s.store.SavePairedDevice(dev); err != nil {
		t.Fatal(err)
	}
	if err := a.s.SyncShare(t.Context(), id, true); err == nil {
		t.Fatal("expected sync to fail with unreachable address")
	}

	// Update via PUT /api/shares/{id} with memberAddresses and verify sync recovers.
	body, _ := json.Marshal(map[string]any{
		"name":            sh.Name,
		"path":            sh.Path,
		"peerAddress":     sh.PeerAddress,
		"memberAddresses": map[string]string{b.id: realAddr},
		"autoSync":        false,
		"intervalSeconds": 30,
	})
	rec := httptest.NewRecorder()
	a.s.Handler().ServeHTTP(rec, httptest.NewRequest("PUT", "/api/shares/"+id, bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/shares/%s failed: %d %s", id, rec.Code, rec.Body.String())
	}
	updatedShare, _ := a.s.store.Share(id)
	if updatedShare.Members[0].Address != realAddr {
		t.Fatalf("expected member address %s, got %s", realAddr, updatedShare.Members[0].Address)
	}
	writeTestFile(t, a.dir, "doc.txt", "v2")
	if err := a.s.SyncShare(t.Context(), id, true); err != nil {
		t.Fatalf("sync did not recover after updating member address: %v", err)
	}
	assertTestFile(t, b.dir, "doc.txt", "v2")

	// Verify transfer falls back across candidate addresses when primary address is unreachable.
	dev, _ = a.s.store.PairedDevice(b.id)
	dev.Addresses = []string{"127.0.0.1:1", realAddr}
	dev.LastSeen = time.Now().Add(-10 * time.Minute)
	if err := a.s.store.SavePairedDevice(dev); err != nil {
		t.Fatal(err)
	}
	content := []byte("fallback transfer payload")
	task, err := a.s.CreateTransfer(b.id, []TransferFile{{Name: "fallback.txt", Size: int64(len(content))}})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "fallback.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(content)
	_ = mw.Close()
	if err := a.s.UploadTransfer(context.Background(), task.ID, multipart.NewReader(&buf, mw.Boundary()), nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, err := a.s.transfers.Task(task.ID)
		if err == nil && current.State == "complete" {
			break
		}
		if err == nil && current.State == "failed" {
			t.Fatalf("transfer failed despite fallback address: %s", current.Message)
		}
		time.Sleep(25 * time.Millisecond)
	}
	finalTask, _ := a.s.transfers.Task(task.ID)
	if finalTask.State != "complete" {
		t.Fatalf("expected transfer complete, got %s (%s)", finalTask.State, finalTask.Message)
	}
	refreshed, _ := a.s.store.PairedDevice(b.id)
	if time.Since(refreshed.LastSeen) > 30*time.Second {
		t.Fatalf("expected transfer to refresh LastSeen, got %v", refreshed.LastSeen)
	}
}

func TestRejectShareInvitationRemovesPendingInvitation(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	writeTestFile(t, a.dir, "a.txt", "hello")
	body, _ := json.Marshal(map[string]any{
		"deviceId": b.id, "name": "共享资料", "path": a.dir,
		"role": model.RoleCollaborator, "autoSync": false, "intervalSeconds": 30,
	})
	rec := httptest.NewRecorder()
	a.s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/shares/invite", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite failed: %d %s", rec.Code, rec.Body.String())
	}
	invs := b.s.ShareInvitations()
	if len(invs) != 1 {
		t.Fatalf("expected 1 invitation, got %d", len(invs))
	}
	del := httptest.NewRecorder()
	b.s.Handler().ServeHTTP(del, httptest.NewRequest("DELETE", "/api/share-invitations/"+invs[0].ID, nil))
	if del.Code != http.StatusOK {
		t.Fatalf("DELETE invitation failed: %d %s", del.Code, del.Body.String())
	}
	if len(b.s.ShareInvitations()) != 0 || len(b.s.store.Config().ShareInvitations) != 0 {
		t.Fatal("invitation was not removed from memory and store")
	}
	again := httptest.NewRecorder()
	b.s.Handler().ServeHTTP(again, httptest.NewRequest("DELETE", "/api/share-invitations/"+invs[0].ID, nil))
	if again.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second delete, got %d", again.Code)
	}
}

func TestDefaultMergeLineLevelThreeWayAndPreserveMode(t *testing.T) {
	base := "line1\nline2\nline3\nline4\nline5\n"
	local := "line1-local\nline2\nline3\nline4\nline5\n"
	remote := "line1\nline2\nline3\nline4\nline5-remote\n"
	merged := defaultMerge(base, local, remote, "A", "B")
	wantClean := "line1-local\nline2\nline3\nline4\nline5-remote\n"
	if merged != wantClean {
		t.Fatalf("expected clean 3-way line merge:\ngot:\n%q\nwant:\n%q", merged, wantClean)
	}

	localConflict := "line1\nline2\nline3-A\nline4\nline5\n"
	remoteConflict := "line1\nline2\nline3-B\nline4\nline5\n"
	partial := defaultMerge(base, localConflict, remoteConflict, "A", "B")
	if !strings.HasPrefix(partial, "line1\nline2\n<<<<<<< A\nline3-A\n=======\nline3-B\n>>>>>>> B\nline4\nline5\n") {
		t.Fatalf("unexpected localized conflict merge:\n%q", partial)
	}

	noBase := defaultMerge("", "header\nbody-A\nfooter\n", "header\nbody-B\nfooter\n", "A", "B")
	if noBase != "header\n<<<<<<< A\nbody-A\n=======\nbody-B\n>>>>>>> B\nfooter\n" {
		t.Fatalf("unexpected no-base merge:\n%q", noBase)
	}

	// Verify ConflictContent exposes ShareName and ResolveConflict preserves executable mode on Unix.
	s := basicService(t)
	root := t.TempDir()
	if err := s.store.AddShare(model.Share{ID: "sh1", Name: "脚本仓库", Path: root, State: "active"}); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(root, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveConflict(model.Conflict{
		ID: "c-exec", ShareID: "sh1", Path: "run.sh", Kind: "modify-modify",
		LocalDevice: "A", RemoteDevice: "B", Status: "pending",
	}); err != nil {
		t.Fatal(err)
	}
	cc, err := s.ConflictContent("c-exec")
	if err != nil {
		t.Fatal(err)
	}
	if cc.ShareName != "脚本仓库" {
		t.Fatalf("expected shareName 脚本仓库, got %q", cc.ShareName)
	}
	if err := s.ResolveConflict(t.Context(), "c-exec", "merged", "#!/bin/sh\necho merged\n"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(scriptPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable bit preserved, got %o", info.Mode().Perm())
		}
	}
}

func TestUnpairActivityLogReflectsRemainingActiveGroupShares(t *testing.T) {
	ns := groupNodes(t, 3)
	a, b, c := ns[0], ns[1], ns[2]
	writeTestFile(t, a.dir, "shared.txt", "abc")
	id := groupLink(t, "", a, b, model.RoleCollaborator, false)
	groupLink(t, id, a, c, model.RoleFollower, false)

	rec := httptest.NewRecorder()
	a.s.Handler().ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/paired-devices/"+c.id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unpair C failed: %d %s", rec.Code, rec.Body.String())
	}
	acts := a.s.Activities()
	if len(acts) == 0 || strings.Contains(acts[0].Message, "关联同步已停用") || !strings.Contains(acts[0].Message, "继续与其他设备同步") {
		t.Fatalf("unexpected unpair log for active multi-device group: %+v", acts)
	}
}

func TestVirtualInterfaceAndUniqueSavePathHelpers(t *testing.T) {
	for _, name := range []string{"docker0", "veth1234", "br-abcdef", "tailscale0", "wg0", "utun3"} {
		if !isVirtualInterface(name) {
			t.Fatalf("expected %q to be classified as virtual", name)
		}
	}
	for _, name := range []string{"eth0", "wlan0", "en0", "enp3s0"} {
		if isVirtualInterface(name) {
			t.Fatalf("expected %q to be classified as physical", name)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := uniqueSavePath(dir, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(next) != "report (1).txt" {
		t.Fatalf("expected report (1).txt, got %s", next)
	}
}

func TestStatusTransfersAndWebUISupportDeterministicETagPolling(t *testing.T) {
	s := basicService(t)
	now := time.Now()
	s.mu.Lock()
	for i := range 4 {
		id := fmt.Sprintf("pair-%d", i)
		s.pairingRequests[id] = pendingPair{
			Request: model.PairingRequest{
				ID: id, DeviceID: fmt.Sprintf("dev-%d", i), DeviceName: fmt.Sprintf("Device %d", i),
				PublicKey: fmt.Sprintf("pk-%d", i), Code: "123456", ExpiresAt: now.Add(time.Duration(30+i) * time.Second),
			},
			Approved: i%2 == 0,
		}
		invID := fmt.Sprintf("inv-%d", i)
		s.shareInvitations[invID] = model.ShareInvitation{
			ID: invID, ShareID: fmt.Sprintf("sh-%d", i), Name: fmt.Sprintf("Folder %d", i),
			DeviceID: fmt.Sprintf("dev-%d", i), DeviceName: fmt.Sprintf("Device %d", i), CreatedAt: now.Add(time.Duration(i) * time.Second),
		}
	}
	s.mu.Unlock()

	handler := s.Handler()
	for _, endpoint := range []string{"/api/status", "/api/transfers", "/app.js", "/"} {
		first := httptest.NewRecorder()
		handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if first.Code != http.StatusOK {
			t.Fatalf("%s initial status=%d", endpoint, first.Code)
		}
		etag := first.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("%s missing ETag header", endpoint)
		}
		for round := range 5 {
			req := httptest.NewRequest(http.MethodGet, endpoint, nil)
			req.Header.Set("If-None-Match", etag)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
				t.Fatalf("%s round %d expected 304 empty body, got %d (%d bytes)", endpoint, round, rec.Code, rec.Body.Len())
			}
		}
	}

	// Mutating state must invalidate /api/status ETag and return 200 OK.
	firstStatus := httptest.NewRecorder()
	handler.ServeHTTP(firstStatus, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	oldETag := firstStatus.Header().Get("ETag")
	if err := s.store.SetDeviceName("Updated Host"); err != nil {
		t.Fatal(err)
	}
	afterReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	afterReq.Header.Set("If-None-Match", oldETag)
	afterRec := httptest.NewRecorder()
	handler.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusOK || afterRec.Header().Get("ETag") == oldETag {
		t.Fatalf("expected 200 and new ETag after state change, got %d etag=%s", afterRec.Code, afterRec.Header().Get("ETag"))
	}
}

func TestRetryTransferHardlinkIsolationAndTamperRejection(t *testing.T) {
	a, b := transferPair(t)
	cfg := b.transfers.Settings()
	cfg.AutoReceive = false
	if err := b.SetTransferSettings(cfg); err != nil {
		t.Fatal(err)
	}

	failed := sendTestTransfer(t, a, b, []string{"immutable payload v1", "second file"})
	if failed.State != "failed" {
		t.Fatalf("expected initial send failure when receiver disabled, got %s", failed.State)
	}

	// Enable receiver, retry, and verify removing original task files keeps retried files intact.
	cfg.AutoReceive = true
	if err := b.SetTransferSettings(cfg); err != nil {
		t.Fatal(err)
	}
	retried, err := a.RetryTransfer(failed.ID)
	if err != nil {
		t.Fatalf("RetryTransfer failed: %v", err)
	}
	retried = waitTransfer(t, a, retried.ID)
	if retried.State != "complete" {
		t.Fatalf("expected retried transfer complete, got %s (%s)", retried.State, retried.Message)
	}
	if err := a.transfers.Remove(failed.ID, true); err != nil {
		t.Fatal(err)
	}
	// Even after deleting the original task's blobs, the retried task's blobs remain valid and retryable.
	secondRetry, err := a.RetryTransfer(retried.ID)
	if err != nil {
		t.Fatalf("second RetryTransfer after removing original task failed: %v", err)
	}
	secondRetry = waitTransfer(t, a, secondRetry.ID)
	if secondRetry.State != "complete" {
		t.Fatalf("expected second retry complete, got %s (%s)", secondRetry.State, secondRetry.Message)
	}

	// Tamper with staged blob and ensure RetryTransfer detects hash mismatch without leaking an active task.
	blobPath := filepath.Join(secondRetry.StorageDir, secondRetry.Files[0].Blob)
	if err := os.Chmod(blobPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, []byte("corrupted payload!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RetryTransfer(secondRetry.ID); err == nil || !strings.Contains(err.Error(), "发送缓存发生变化") {
		t.Fatalf("expected tamper rejection, got %v", err)
	}
}

func TestSteadyStateNoChangeSyncPreservesSubsequentEdits(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	writeTestFile(t, a.dir, "alpha.txt", "alpha-1")
	writeTestFile(t, a.dir, "nested/beta.txt", "beta-1")
	id := groupLink(t, "", a, b, model.RoleCollaborator, false)

	beforeTime := a.s.store.LastSyncTime(id, b.id)
	time.Sleep(25 * time.Millisecond)
	for range 3 {
		if err := a.s.SyncShare(t.Context(), id, false); err != nil {
			t.Fatal(err)
		}
		verifyGroupApplied(t, b, id)
	}
	afterTime := a.s.store.LastSyncTime(id, b.id)
	if !afterTime.After(beforeTime) {
		t.Fatalf("expected LastSyncTime to advance on no-change sync: before=%v after=%v", beforeTime, afterTime)
	}
	writeTestFile(t, b.dir, "nested/beta.txt", "beta-2")
	if err := a.s.SyncShare(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	assertTestFile(t, a.dir, "nested/beta.txt", "beta-2")
}

func TestLargeFileLocalizedThreeWayMergeAndConflictIndex(t *testing.T) {
	const totalLines = 6000
	var baseBuf, localBuf, remoteBuf strings.Builder
	for i := range totalLines {
		line := fmt.Sprintf("section-%04d: unchanged shared content\n", i)
		baseBuf.WriteString(line)
		switch i {
		case 12:
			localBuf.WriteString("section-0012: edited on laptop\n")
		default:
			localBuf.WriteString(line)
		}
		switch i {
		case 5980:
			remoteBuf.WriteString("section-5980: edited on workstation\n")
		default:
			remoteBuf.WriteString(line)
		}
	}
	merged := defaultMerge(baseBuf.String(), localBuf.String(), remoteBuf.String(), "Laptop", "Workstation")
	if strings.Contains(merged, "<<<<<<< ") {
		t.Fatal("expected clean 3-way line merge on 6,000-line file with non-overlapping localized edits")
	}
	if !strings.Contains(merged, "section-0012: edited on laptop\n") || !strings.Contains(merged, "section-5980: edited on workstation\n") {
		t.Fatal("merged output missing localized edits")
	}

	// Verify Store.Conflict(id) O(1) index, external update invalidation, corruption eviction, and whitespace device name rejection.
	s := basicService(t)
	if err := s.store.SetDeviceName("   \t\n "); err == nil || !strings.Contains(err.Error(), "设备名称不能为空") {
		t.Fatalf("expected Chinese empty device name error, got %v", err)
	}
	for i := range 25 {
		if err := s.store.SaveConflict(model.Conflict{
			ID: fmt.Sprintf("idx-%02d", i), ShareID: "share-idx", Path: fmt.Sprintf("doc-%02d.md", i),
			Kind: "modify-modify", Status: "pending", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := s.store.Conflict("idx-17")
	if err != nil || !ok || got.Path != "doc-17.md" {
		t.Fatalf("Conflict(idx-17) failed: ok=%v err=%v got=%+v", ok, err, got)
	}
	// External valid modification on disk must be picked up by Conflict(id).
	targetPath := filepath.Join(s.store.Dir(), "conflicts", "share-idx", "idx-17.json")
	got.Status = "resolved"
	raw, _ := json.Marshal(got)
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(targetPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	updated, ok, err := s.store.Conflict("idx-17")
	if err != nil || !ok || updated.Status != "resolved" {
		t.Fatalf("expected updated status resolved, got ok=%v err=%v status=%q", ok, err, updated.Status)
	}
	// External deletion must return ok=false cleanly.
	if err := os.Remove(targetPath); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.store.Conflict("idx-17"); err != nil || ok {
		t.Fatalf("expected deleted conflict ok=false, got ok=%v err=%v", ok, err)
	}
}

func TestBatchedTransferProgressFlushesSmallEmptyAndMultiChunkFiles(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	small := []byte("13-byte-hello")
	multi := bytes.Repeat([]byte("chunk-data-01234"), 40*1024) // 640 KiB (> 256 KiB flush threshold)
	files := []TransferFile{
		{Name: "empty.txt", Size: 0},
		{Name: "small.txt", Size: int64(len(small))},
		{Name: "multi.bin", Size: int64(len(multi))},
	}
	task, err := a.s.CreateTransfer(b.id, files)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, item := range []struct {
		name string
		data []byte
	}{{"empty.txt", nil}, {"small.txt", small}, {"multi.bin", multi}} {
		part, err := mw.CreateFormFile("file", item.name)
		if err != nil {
			t.Fatal(err)
		}
		if len(item.data) > 0 {
			if _, err := part.Write(item.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.s.UploadTransfer(t.Context(), task.ID, multipart.NewReader(&body, mw.Boundary()), nil); err != nil {
		t.Fatal(err)
	}
	wantTotal := int64(len(small) + len(multi))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sent, err := a.s.transfers.Task(task.ID)
		if err == nil && sent.State == "failed" {
			t.Fatalf("transfer failed: %s", sent.Message)
		}
		received := b.s.Transfers()
		if err == nil && sent.State == "complete" && len(received) == 1 && received[0].State == "complete" {
			if sent.Done != wantTotal || sent.Total != wantTotal {
				t.Fatalf("sender done=%d total=%d want=%d", sent.Done, sent.Total, wantTotal)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	sentFinal, err := a.s.transfers.Task(task.ID)
	if err != nil || sentFinal.State != "complete" || sentFinal.Done != wantTotal {
		t.Fatalf("unexpected sender final task: err=%v task=%+v", err, sentFinal)
	}
	received := b.s.Transfers()
	if len(received) != 1 || received[0].State != "complete" || received[0].Done != wantTotal {
		t.Fatalf("unexpected receiver tasks: %+v", received)
	}
}

func TestControlConnCancellationAndProtocolIDValidation(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]

	// 1. A peer that completes TLS 1.3 handshake and stalls must cancel promptly without starving peerControlMu.
	stalledCert, err := b.s.identityCertificate()
	if err != nil {
		t.Fatal(err)
	}
	rawListener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{stalledCert},
		MinVersion:   tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	defer func() {
		close(done)
		_ = rawListener.Close()
	}()
	go func() {
		for {
			conn, acceptErr := rawListener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
				<-done
			}(conn)
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := a.s.StartPairing(ctx, "", rawListener.Addr().String()); err == nil {
		t.Fatal("expected stalled StartPairing to fail on context cancellation")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stalled StartPairing took too long to cancel: %v", elapsed)
	}
	if !a.s.peerControlMu.TryLock() {
		t.Fatal("peerControlMu remained locked after cancelled control call")
	}
	a.s.peerControlMu.Unlock()

	// 2. Malicious path-traversal RequestID in pair_request must be rejected at protocol boundary.
	unpaired := basicService(t)
	if err := unpaired.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unpaired.Stop)
	ucfg := unpaired.store.Config()
	conn, err := unpaired.dialTLS(t.Context(), fmt.Sprintf("127.0.0.1:%d", a.s.ListenPort()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	f := protocol.NewFramer(conn)
	if err := f.WriteJSON(protocol.Hello{Type: "hello", Protocol: model.ProtocolVersion, Operation: "pair_request", DeviceID: ucfg.DeviceID, DeviceName: "Attacker", ListenPort: unpaired.ListenPort()}); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteJSON(protocol.PairRequest{Type: "pair_request", RequestID: "../../paired-devices/" + b.id, ClientNonce: "nonce", DeviceID: ucfg.DeviceID, DeviceName: "Attacker", PublicKey: ucfg.IdentityPublicKey}); err != nil {
		t.Fatal(err)
	}
	var pairRes protocol.Result
	if err := f.ReadJSON(&pairRes); err != nil {
		t.Fatal(err)
	}
	if pairRes.OK || len(a.s.PairingRequests()) != 0 {
		t.Fatalf("expected path-traversal pair_request to be rejected, got res=%+v requests=%+v", pairRes, a.s.PairingRequests())
	}

	// 3. Malicious path-traversal ShareInvite ID from a peer must also be rejected.
	bcfg := b.s.store.Config()
	invConn, _, err := b.s.dialPaired(t.Context(), model.PairedDevice{
		ID: a.id, PublicKey: a.s.store.Config().IdentityPublicKey,
		Addresses: []string{fmt.Sprintf("127.0.0.1:%d", a.s.ListenPort())},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer invConn.Close()
	invFramer := protocol.NewFramer(invConn)
	if err := invFramer.WriteJSON(protocol.Hello{Type: "hello", Protocol: model.ProtocolVersion, Operation: "share_invite", DeviceID: bcfg.DeviceID, DeviceName: bcfg.DeviceName, ListenPort: b.s.ListenPort()}); err != nil {
		t.Fatal(err)
	}
	if err := invFramer.WriteJSON(protocol.ShareInvite{Type: "share_invite", ID: "../bad-invite", ShareID: "validshare12", Name: "Docs"}); err != nil {
		t.Fatal(err)
	}
	var invRes protocol.Result
	if err := invFramer.ReadJSON(&invRes); err != nil {
		t.Fatal(err)
	}
	if invRes.OK || len(a.s.ShareInvitations()) != 0 {
		t.Fatalf("expected unsafe share_invite ID to be rejected, got res=%+v invs=%+v", invRes, a.s.ShareInvitations())
	}
}

func TestPromotedLegacyGroupAccumulatesStats(t *testing.T) {
	ns := groupNodes(t, 2)
	a, b := ns[0], ns[1]
	writeTestFile(t, a.dir, "seed.txt", "hello-legacy")
	share, err := a.s.InviteShare(t.Context(), b.id, "兼容空间", a.dir, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	invs := b.s.ShareInvitations()
	if len(invs) != 1 {
		t.Fatalf("expected 1 legacy invitation, got %d", len(invs))
	}
	if _, err := b.s.AcceptShareInvitation(t.Context(), invs[0].ID, b.dir, false, 30); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		aSt := a.s.Statuses()[share.ID]
		bSt := b.s.Statuses()[share.ID]
		if aSt.State == "synced" && bSt.State == "synced" {
			aLock := a.s.lockFor(share.ID)
			aLock.Lock()
			aLock.Unlock()
			bLock := b.s.lockFor(share.ID)
			bLock.Lock()
			bLock.Unlock()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initial legacy sync did not finish: A=%+v B=%+v", aSt, bSt)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertTestFile(t, b.dir, "seed.txt", "hello-legacy")
	// Promote A's legacy share to a group with B as a Legacy member.
	saved, ok := a.s.store.Share(share.ID)
	if !ok {
		t.Fatal("missing share on A")
	}
	if err := promoteLegacy(&saved); err != nil {
		t.Fatal(err)
	}
	if err := a.s.store.UpdateShare(saved); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, a.dir, "added.txt", "sent-via-promoted-group")
	if err := a.s.SyncShare(t.Context(), share.ID, true); err != nil {
		t.Fatal(err)
	}
	assertTestFile(t, b.dir, "added.txt", "sent-via-promoted-group")
	st := a.s.Statuses()[share.ID]
	if st.State != "synced" || st.FilesSent != 1 {
		t.Fatalf("expected promoted group FilesSent=1, got %+v", st)
	}
}
