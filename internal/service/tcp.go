package service

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"polysync/internal/model"
	"polysync/internal/protocol"
	"polysync/internal/rootidentity"
	"polysync/internal/syncer"
)

const sessionTimeout = 2 * time.Hour

type responseFrame struct {
	Type              string     `json:"type"`
	Nonce             string     `json:"nonce"`
	ServerDeviceID    string     `json:"serverDeviceId"`
	ServerDeviceName  string     `json:"serverDeviceName"`
	Plan              model.Plan `json:"plan"`
	OK                bool       `json:"ok"`
	Code              string     `json:"code"`
	Message           string     `json:"message"`
	Sent              int        `json:"sent"`
	Received          int        `json:"received"`
	Conflicts         int        `json:"conflicts"`
	ResolvedConflicts []string   `json:"resolvedConflicts"`
}

func (s *Service) SyncShare(ctx context.Context, shareID string, manual bool) error {
	if err := s.beginSyncWork(); err != nil {
		return err
	}
	defer s.endSyncWork()
	lock := s.lockFor(shareID)
	if !lock.TryLock() {
		return ErrBusy
	}
	defer lock.Unlock()
	share, exists := s.store.Share(shareID)
	if !exists {
		return fmt.Errorf("sync folder not found")
	}
	return s.syncShareLocked(ctx, share, manual)
}

func (s *Service) syncShareLocked(ctx context.Context, share model.Share, manual bool) error {
	if share.State == "unpaired" {
		return errors.New("此同步已因取消配对而停用，请重新配对并创建同步邀请")
	}

	if err := s.checkLocalRoot(ctx, share, true); err != nil {
		return err
	}
	s.clearRootPause(share.ID)
	if share.LocalRole != "" {
		return s.syncGroup(ctx, share, manual)
	}
	return s.syncLegacyLocked(ctx, share, manual)
}

func (s *Service) syncLegacyLocked(ctx context.Context, share model.Share, manual bool) error {
	_, err := s.syncLegacyWithStats(ctx, share, manual, true)
	return err
}

func (s *Service) syncLegacyWithStats(ctx context.Context, share model.Share, manual, standalone bool) (groupStats, error) {
	fail := func(shareID string, err error) (groupStats, error) {
		if standalone {
			return groupStats{}, s.syncFailed(shareID, err)
		}
		if errors.Is(err, errRootPaused) {
			return groupStats{}, err
		}
		if sh, ok := s.store.Share(shareID); ok && sh.RootID != "" && s.ctx.Err() == nil {
			if unavailable := rootidentity.Check(sh.Path, sh.RootID); unavailable != nil {
				return groupStats{}, rootPauseError(unavailable)
			}
		}
		return groupStats{}, err
	}
	ctx, volume, err := s.openVolume(ctx, share, true)
	if err != nil {
		return groupStats{}, err
	}
	defer volume.dir.Close()
	shareID := share.ID
	now := time.Now()
	if standalone {
		s.updateStatus(shareID, func(status *model.RuntimeStatus) {
			status.State = "syncing"
			status.Message = "正在连接设备…"
			status.LastAttempt = now
		})
	}
	if share.PeerDeviceID == "" {
		return fail(shareID, errors.New("旧版同步空间需要先完成设备配对并重新邀请"))
	}
	pairedDevice, paired := s.store.PairedDevice(share.PeerDeviceID)
	if !paired {
		return fail(shareID, errors.New("对端设备尚未配对"))
	}
	connection, address, err := s.dialPaired(ctx, pairedDevice, share.PeerAddress)
	if err != nil {
		return fail(shareID, fmt.Errorf("连接设备失败: %w", err))
	}
	defer connection.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stopClose()
	stopServiceClose := context.AfterFunc(s.ctx, func() { _ = connection.Close() })
	defer stopServiceClose()
	_ = connection.SetDeadline(time.Now().Add(sessionTimeout))
	framer := protocol.NewFramer(connection)
	config := s.store.Config()
	hello := protocol.Hello{
		Type: "hello", Protocol: model.ProtocolVersion, ShareID: share.ID, DeviceID: config.DeviceID,
		DeviceName: config.DeviceName, ListenPort: s.listenPort, Manual: manual, Operation: "sync",
	}
	if err := framer.WriteJSON(hello); err != nil {
		return fail(shareID, err)
	}
	var response responseFrame
	if err := framer.ReadJSON(&response); err != nil {
		return fail(shareID, err)
	}
	if response.Type != "challenge" {
		return fail(shareID, remoteError(response))
	}
	s.touchPairedDevice(pairedDevice.ID, response.ServerDeviceName, address)

	if standalone {
		s.updateStatus(shareID, func(status *model.RuntimeStatus) {
			status.Message = "正在扫描文件…"
			status.PeerName = response.ServerDeviceName
		})
	}
	manifest, err := volume.scan(ctx)
	if err != nil {
		return fail(shareID, err)
	}
	if err := s.cacheObjects(volume, manifest); err != nil {
		return fail(shareID, err)
	}
	request := protocol.SyncRequest{
		Type: "sync_request", Manifest: manifest, ResolvedConflicts: s.resolvedConflictIDs(share.ID),
	}
	if err := volume.check(); err != nil {
		return fail(shareID, err)
	}
	if err := framer.WriteJSON(request); err != nil {
		return fail(shareID, err)
	}
	response = responseFrame{}
	if err := framer.ReadJSON(&response); err != nil {
		return fail(shareID, err)
	}
	if response.Type != "plan" {
		return fail(shareID, remoteError(response))
	}
	plan := response.Plan
	resolved := response.ResolvedConflicts
	historyRoot := filepath.Join(s.store.Dir(), "history", share.ID)
	if standalone {
		s.updateStatus(shareID, func(status *model.RuntimeStatus) { status.Message = "正在传输文件…" })
	}

	for _, transfer := range plan.ClientSends {
		if err := syncer.SendFile(ctx, framer, share.Path, transfer); err != nil {
			return fail(shareID, err)
		}
	}
	if err := volume.check(); err != nil {
		return fail(shareID, err)
	}
	if err := framer.WriteJSON(protocol.Marker{Type: "uploads_done"}); err != nil {
		return fail(shareID, err)
	}
	for _, filePath := range plan.ClientDeletes {
		if err := syncer.DeletePlannedFile(ctx, share.Path, filePath, historyRoot, scannedHash(manifest, filePath)); err != nil {
			return fail(shareID, err)
		}
	}
	for _, transfer := range plan.ServerSends {
		if err := syncer.ReceiveFile(ctx, framer, share.Path, historyRoot, transfer, scannedHash(manifest, transfer.Dest)); err != nil {
			return fail(shareID, err)
		}
	}
	var complete responseFrame
	if err := framer.ReadJSON(&complete); err != nil || complete.Type != "transfers_done" {
		if err == nil {
			err = errors.New("unexpected transfer completion frame")
			if complete.Type == "result" {
				err = remoteError(complete)
			}
		}
		return fail(shareID, err)
	}
	var finalManifest []model.Entry
	if len(plan.ClientSends) == 0 && len(plan.ClientDeletes) == 0 && len(plan.ServerSends) == 0 && len(plan.Conflicts) == 0 {
		if err := volume.check(); err != nil {
			return fail(shareID, err)
		}
		finalManifest = manifest
	} else {
		finalManifest, err = volume.scan(ctx)
		if err != nil {
			return fail(shareID, err)
		}
		if err := s.cacheObjects(volume, finalManifest); err != nil {
			return fail(shareID, err)
		}
	}
	if err := s.savePlanConflicts(share, plan, false, config.DeviceName, pairedDevice.Name); err != nil {
		return fail(shareID, err)
	}
	if err := framer.WriteJSON(protocol.Ack{Type: "ack", Manifest: finalManifest}); err != nil {
		return fail(shareID, err)
	}
	response = responseFrame{}
	if err := framer.ReadJSON(&response); err != nil {
		return fail(shareID, err)
	}
	if response.Type != "result" || !response.OK {
		return fail(shareID, remoteError(response))
	}
	if err := volume.check(); err != nil {
		return fail(shareID, err)
	}
	if err := s.store.SaveBaseline(share.ID, response.ServerDeviceID, finalManifest); err != nil {
		return fail(shareID, err)
	}
	if err := s.autoResolveConflicts(share.ID, finalManifest); err != nil {
		return fail(shareID, err)
	}
	if err := s.markConflictsResolved(share.ID, resolved); err != nil {
		return fail(shareID, err)
	}
	stats := groupStats{
		sent:      len(plan.ClientSends),
		received:  len(plan.ServerSends),
		deleted:   len(plan.ClientDeletes),
		conflicts: len(plan.Conflicts),
	}
	if standalone {
		s.syncSucceeded(shareID, response.ServerDeviceName, stats.sent, stats.received, stats.conflicts)
	}
	return stats, nil
}

func (s *Service) handleConnection(ctx context.Context, connection *tls.Conn) {
	_ = connection.SetDeadline(time.Now().Add(8 * time.Second))
	framer := protocol.NewFramer(connection)
	var hello protocol.Hello
	if err := framer.ReadJSONLimit(&hello, 64<<10); err != nil {
		return
	}
	if hello.Type != "hello" || hello.Protocol != model.ProtocolVersion {
		_ = writeError(framer, "protocol", "协议版本不兼容")
		return
	}
	switch hello.Operation {
	case "pair_request", "pair_confirm", "share_invite", "share_accept", "group_invite", "group_accept":
		s.peerControlMu.RLock()
		defer s.peerControlMu.RUnlock()
	}
	switch hello.Operation {
	case "group_invite", "group_accept":
		var err error
		if hello.Operation == "group_invite" {
			err = s.handleGroupInvite(connection, framer, hello)
		} else {
			err = s.handleGroupAccept(connection, framer, hello)
		}
		if err != nil {
			_ = writeError(framer, "group", err.Error())
		}
		return
	case "group_sync":
		if err := s.beginSyncWork(); err != nil {
			_ = writeError(framer, "updating", err.Error())
			return
		}
		defer s.endSyncWork()
		if err := s.receiveGroup(ctx, connection, framer, hello); err != nil {
			_ = writeSyncError(framer, "group", err)
		}
		return
	case "transfer":
		_ = connection.SetDeadline(time.Now().Add(sessionTimeout))
		s.handleTransfer(ctx, connection, framer, hello)
		return
	case "identify":
		config := s.store.Config()
		_ = framer.WriteJSON(protocol.PairResult{Type: "identify_result", OK: true, DeviceID: config.DeviceID, DeviceName: config.DeviceName, PublicKey: config.IdentityPublicKey})
		return
	case "pair_request":
		s.handlePairRequest(connection, framer, hello)
		return
	case "pair_confirm":
		s.handlePairConfirm(connection, framer, hello)
		return
	case "share_invite":
		s.handleShareInvite(connection, framer, hello)
		return
	case "share_accept":
		s.handleShareAccept(connection, framer, hello)
		return
	case "sync":
		if err := s.beginSyncWork(); err != nil {
			_ = writeError(framer, "updating", err.Error())
			return
		}
		defer s.endSyncWork()
	default:
		_ = writeError(framer, "operation", "未知操作")
		return
	}
	pairedDevice, paired := s.store.PairedDevice(hello.DeviceID)
	peerKey, peerErr := peerIdentity(connection)
	if !paired || peerErr != nil || peerKey != pairedDevice.PublicKey {
		_ = writeError(framer, "unpaired", "设备尚未配对或身份不匹配")
		return
	}
	share, exists := s.store.Share(hello.ShareID)
	if !exists {
		_ = writeError(framer, "unknown_share", "此设备未配置该同步文件夹")
		return
	}
	lock := s.lockFor(share.ID)
	if !lock.TryLock() {
		_ = writeError(framer, "busy", "对端正在执行另一轮同步，请稍后重试")
		return
	}
	defer lock.Unlock()
	share, exists = s.store.Share(hello.ShareID)
	if !exists {
		_ = writeError(framer, "unknown_share", "此设备未配置该同步文件夹")
		return
	}
	legacyPeer := share.PeerDeviceID == hello.DeviceID
	if share.LocalRole != "" {
		m, ok := shareMember(share, hello.DeviceID)
		legacyPeer = ok && m.Legacy && m.State == "active" && share.LocalRole == model.RoleCollaborator
	}
	if !legacyPeer || share.State != "active" {
		_ = writeError(framer, "share_auth", "该设备未获授权访问此同步文件夹")
		return
	}
	_ = connection.SetDeadline(time.Now().Add(sessionTimeout))
	ctx, volume, err := s.openVolume(ctx, share, true)
	if err != nil {
		_ = writeSyncError(framer, "scan", err)
		return
	}
	defer volume.dir.Close()
	nonce := randomNonce()
	config := s.store.Config()
	if err := framer.WriteJSON(protocol.Challenge{
		Type: "challenge", Nonce: nonce, ServerDeviceID: config.DeviceID, ServerDeviceName: config.DeviceName,
	}); err != nil {
		return
	}
	var request protocol.SyncRequest
	if err := framer.ReadJSON(&request); err != nil {
		return
	}
	if request.Type != "sync_request" {
		_ = writeError(framer, "auth", "同步请求无效")
		return
	}
	s.learnPeer(share, hello, connection.RemoteAddr())
	s.updateStatus(share.ID, func(status *model.RuntimeStatus) {
		status.State = "syncing"
		status.Message = "正在与 " + hello.DeviceName + " 同步…"
		status.PeerName = hello.DeviceName
		status.LastAttempt = time.Now()
	})
	serverManifest, err := volume.scan(ctx)
	if err != nil {
		_ = writeSyncError(framer, "scan", err)
		s.syncFailed(share.ID, err)
		return
	}
	if err := s.cacheObjects(volume, serverManifest); err != nil {
		_ = writeSyncError(framer, "objects", err)
		s.syncFailed(share.ID, err)
		return
	}
	baseline, err := s.store.LoadBaseline(share.ID, hello.DeviceID)
	if err != nil {
		_ = writeError(framer, "state", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	plan := s.planSync(serverManifest, request.Manifest, baseline, hello.DeviceName, time.Now())
	historyRoot := filepath.Join(s.store.Dir(), "history", share.ID)
	if err := volume.check(); err != nil {
		_ = writeSyncError(framer, "scan", err)
		s.syncFailed(share.ID, err)
		return
	}
	if err := framer.WriteJSON(protocol.PlanMessage{Type: "plan", Plan: plan, ResolvedConflicts: s.resolvedConflictIDs(share.ID)}); err != nil {
		s.syncFailed(share.ID, err)
		return
	}
	for _, transfer := range plan.ClientSends {
		if err := syncer.ReceiveFile(ctx, framer, share.Path, historyRoot, transfer, scannedHash(serverManifest, transfer.Dest)); err != nil {
			_ = writeSyncError(framer, "receive", err)
			s.syncFailed(share.ID, err)
			return
		}
	}
	var uploadsDone protocol.Marker
	if err := framer.ReadJSON(&uploadsDone); err != nil || uploadsDone.Type != "uploads_done" {
		if err == nil {
			err = errors.New("unexpected upload completion frame")
		}
		s.syncFailed(share.ID, err)
		return
	}
	for _, filePath := range plan.ServerDeletes {
		if err := syncer.DeletePlannedFile(ctx, share.Path, filePath, historyRoot, scannedHash(serverManifest, filePath)); err != nil {
			_ = writeSyncError(framer, "delete", err)
			s.syncFailed(share.ID, err)
			return
		}
	}
	for _, transfer := range plan.ServerSends {
		if err := syncer.SendFile(ctx, framer, share.Path, transfer); err != nil {
			s.syncFailed(share.ID, err)
			return
		}
	}
	if err := framer.WriteJSON(protocol.Marker{Type: "transfers_done"}); err != nil {
		s.syncFailed(share.ID, err)
		return
	}
	var ack protocol.Ack
	if err := framer.ReadJSON(&ack); err != nil || ack.Type != "ack" {
		if err == nil {
			err = errors.New("unexpected sync acknowledgement")
		}
		s.syncFailed(share.ID, err)
		return
	}
	var finalManifest []model.Entry
	if len(plan.ClientSends) == 0 && len(plan.ServerDeletes) == 0 && len(plan.ServerSends) == 0 && len(plan.Conflicts) == 0 {
		if err := volume.check(); err != nil {
			_ = writeSyncError(framer, "scan", err)
			s.syncFailed(share.ID, err)
			return
		}
		finalManifest = serverManifest
	} else {
		finalManifest, err = volume.scan(ctx)
		if err != nil {
			_ = writeSyncError(framer, "scan", err)
			s.syncFailed(share.ID, err)
			return
		}
		if err := s.cacheObjects(volume, finalManifest); err != nil {
			_ = writeSyncError(framer, "objects", err)
			s.syncFailed(share.ID, err)
			return
		}
	}
	if err := s.savePlanConflicts(share, plan, true, config.DeviceName, hello.DeviceName); err != nil {
		_ = writeError(framer, "conflict", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	if !manifestsEqual(finalManifest, ack.Manifest) {
		err := errors.New("同步期间文件发生变化，将在下一轮重试")
		_ = writeError(framer, "changed", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	if err := volume.check(); err != nil {
		_ = writeSyncError(framer, "scan", err)
		s.syncFailed(share.ID, err)
		return
	}
	if err := s.store.SaveBaseline(share.ID, hello.DeviceID, finalManifest); err != nil {
		_ = writeError(framer, "state", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	if err := s.autoResolveConflicts(share.ID, finalManifest); err != nil {
		_ = writeError(framer, "conflict", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	if err := s.markConflictsResolved(share.ID, request.ResolvedConflicts); err != nil {
		_ = writeError(framer, "conflict", err.Error())
		s.syncFailed(share.ID, err)
		return
	}
	result := protocol.Result{
		Type: "result", OK: true, Message: "同步完成", Sent: len(plan.ServerSends), Received: len(plan.ClientSends), Conflicts: len(plan.Conflicts),
	}
	// Include peer identity in the final frame for baseline storage.
	if err := framer.WriteJSON(struct {
		protocol.Result
		ServerDeviceID   string `json:"serverDeviceId"`
		ServerDeviceName string `json:"serverDeviceName"`
	}{Result: result, ServerDeviceID: config.DeviceID, ServerDeviceName: config.DeviceName}); err != nil {
		s.syncFailed(share.ID, err)
		return
	}
	s.syncSucceeded(share.ID, hello.DeviceName, len(plan.ServerSends), len(plan.ClientSends), len(plan.Conflicts))
}

func (s *Service) learnPeer(share model.Share, hello protocol.Hello, remote net.Addr) {
	peer := remoteAddress(remote, hello.ListenPort)
	if peer == "" {
		return
	}
	s.touchPairedDevice(hello.DeviceID, hello.DeviceName, peer)
	if share.LocalRole != "" {
		m, ok := shareMember(share, hello.DeviceID)
		if !ok || m.Address == peer {
			return
		}
	} else if share.PeerAddress == peer {
		return
	}
	if err := s.store.SetPeerAddress(share.ID, hello.DeviceID, peer); err != nil {
		s.log("warning", share.ID, "保存对端地址失败："+err.Error())
		return
	}
	s.log("info", share.ID, "已记住对端地址 "+peer)
}

func (s *Service) syncFailed(shareID string, err error) error {
	if errors.Is(err, errRootPaused) {
		return s.noteRootPause(shareID, true, err)
	}
	// An unplug can first surface as a raw read or fsync error. Recheck the
	// enrolled location before recording an ordinary failure or losing the
	// interrupted request on a manually synchronized folder.
	if sh, ok := s.store.Share(shareID); ok && sh.RootID != "" && s.ctx.Err() == nil {
		if unavailable := rootidentity.Check(sh.Path, sh.RootID); unavailable != nil {
			return s.noteRootPause(shareID, true, unavailable)
		}
	}
	if errors.Is(err, errRemoteRootPaused) {
		s.updateStatus(shareID, func(status *model.RuntimeStatus) {
			status.State, status.Message = "waiting", err.Error()
		})
		return err
	}
	s.updateStatus(shareID, func(status *model.RuntimeStatus) {
		status.State = "error"
		status.Message = err.Error()
	})
	s.log("error", shareID, err.Error())
	return err
}

func (s *Service) syncSucceeded(shareID, peerName string, sent, received, conflicts int) {
	now := time.Now()
	s.updateStatus(shareID, func(status *model.RuntimeStatus) {
		status.State = "synced"
		status.Message = "同步完成"
		status.LastSync = now
		status.FilesSent = sent
		status.FilesReceived = received
		status.Conflicts = conflicts
		status.PeerName = peerName
	})
	message := fmt.Sprintf("与 %s 同步完成：发送 %d，接收 %d", peerName, sent, received)
	if conflicts > 0 {
		message += fmt.Sprintf("，冲突 %d", conflicts)
	}
	s.log("success", shareID, message)
}

func writeError(framer *protocol.Framer, code, message string) error {
	return framer.WriteJSON(protocol.Result{Type: "result", OK: false, Code: code, Message: message})
}

func writeSyncError(framer *protocol.Framer, code string, err error) error {
	if errors.Is(err, errRootPaused) {
		return writeError(framer, "folder_paused", errRemoteRootPaused.Error())
	}
	return writeError(framer, code, err.Error())
}

func remoteError(response responseFrame) error {
	if response.Code == "folder_paused" {
		return errRemoteRootPaused
	}
	if response.Message == "" {
		return errors.New("对端返回了未知错误")
	}
	return errors.New(response.Message)
}

func randomNonce() string {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

func manifestsEqual(left, right []model.Entry) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]model.Entry(nil), left...)
	right = append([]model.Entry(nil), right...)
	sort.Slice(left, func(i, j int) bool { return left[i].Path < left[j].Path })
	sort.Slice(right, func(i, j int) bool { return right[i].Path < right[j].Path })
	for i := range left {
		if left[i].Path != right[i].Path || left[i].Hash != right[i].Hash || left[i].Size != right[i].Size {
			return false
		}
	}
	return true
}

// Scan returns entries sorted by relative path. Consult only the local scan.
func scannedHash(manifest []model.Entry, path string) string {
	i, found := slices.BinarySearchFunc(manifest, path, func(e model.Entry, path string) int {
		return strings.Compare(e.Path, path)
	})
	if !found {
		return ""
	}
	return manifest[i].Hash
}
