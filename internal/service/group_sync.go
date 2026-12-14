package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"polysync/internal/model"
	"polysync/internal/protocol"
	"polysync/internal/syncer"
)

type groupStats struct {
	sent      int
	received  int
	deleted   int
	conflicts int
}

func (g groupStats) changed() bool {
	return g.sent > 0 || g.received > 0 || g.deleted > 0 || g.conflicts > 0
}

func formatGroupSummary(prefix string, stats groupStats) string {
	var parts []string
	if stats.sent > 0 {
		parts = append(parts, fmt.Sprintf("发送 %d", stats.sent))
	}
	if stats.received > 0 {
		parts = append(parts, fmt.Sprintf("接收 %d", stats.received))
	}
	if stats.deleted > 0 {
		parts = append(parts, fmt.Sprintf("删除 %d", stats.deleted))
	}
	if stats.conflicts > 0 {
		parts = append(parts, fmt.Sprintf("冲突 %d", stats.conflicts))
	}
	if len(parts) == 0 {
		return prefix
	}
	return prefix + "（" + strings.Join(parts, "，") + "）"
}

type groupFrame struct {
	Code     string          `json:"code,omitempty"`
	Resolved []string        `json:"resolved,omitempty"`
	Type     string          `json:"type"`
	Message  string          `json:"message,omitempty"`
	Records  model.Revisions `json:"records,omitempty"`
	Need     []string        `json:"need,omitempty"`
}

func readGroup(f *protocol.Framer, stage string) (groupFrame, error) {
	var frame groupFrame
	if err := f.ReadJSON(&frame); err != nil {
		return frame, err
	}
	if frame.Type != stage {
		if frame.Type == "result" {
			return frame, remoteError(responseFrame{Code: frame.Code, Message: frame.Message})
		}
		return frame, fmt.Errorf("文件夹同步阶段不一致，预期 %s", stage)
	}
	return frame, nil
}

func (s *Service) syncGroup(ctx context.Context, group model.Share, manual bool) error {
	hadSync := !s.Statuses()[group.ID].LastSync.IsZero()
	s.updateStatus(group.ID, func(st *model.RuntimeStatus) {
		st.State = "syncing"
		st.Message = "正在联系文件夹成员…"
		st.LastAttempt = time.Now()
	})
	var failures []error
	var total groupStats
	count := 0
	for _, member := range group.Members {
		if member.State != "active" {
			continue
		}
		if ctx.Err() != nil {
			return s.syncFailed(group.ID, ctx.Err())
		}
		peer, ok := s.store.PairedDevice(member.DeviceID)
		if !ok {
			failures = append(failures, errors.New("成员尚未配对"))
			continue
		}
		var err error
		var stats groupStats
		if member.Legacy {
			legacy := group
			legacy.LocalRole = ""
			legacy.Members = nil
			legacy.PeerDeviceID = member.DeviceID
			legacy.PeerAddress = member.Address
			stats, err = s.syncLegacyWithStats(ctx, legacy, manual, false)
		} else {
			stats, err = s.dialGroupWithStats(ctx, group, member, peer)
		}
		if err == nil {
			total.sent += stats.sent
			total.received += stats.received
			total.deleted += stats.deleted
			total.conflicts += stats.conflicts
		}
		if err != nil {
			if errors.Is(err, errRootPaused) {
				return s.syncFailed(group.ID, err)
			}
			failures = append(failures, fmt.Errorf("%s：%w", peer.Name, err))
		} else {
			count++
		}
	}
	if len(failures) > 0 {
		return s.syncFailed(group.ID, fmt.Errorf("已与 %d 台设备同步，其他连接等待重试：%w", count, errors.Join(failures...)))
	}
	if count == 0 {
		return s.syncFailed(group.ID, errors.New("等待其他设备接受文件夹邀请"))
	}
	s.updateStatus(group.ID, func(st *model.RuntimeStatus) {
		st.State = "synced"
		st.LastSync = time.Now()
		st.FilesSent = total.sent
		st.FilesReceived = total.received
		st.Conflicts = total.conflicts
		st.Message = fmt.Sprintf("已与 %d 台设备同步", count)
	})
	if manual || !hadSync || total.changed() {
		s.log("success", group.ID, formatGroupSummary(fmt.Sprintf("“%s” 已与 %d 台设备同步", group.Name, count), total))
	}
	return nil
}

func (s *Service) dialGroup(ctx context.Context, sh model.Share, m model.ShareMember, peer model.PairedDevice) error {
	_, err := s.dialGroupWithStats(ctx, sh, m, peer)
	return err
}

func (s *Service) dialGroupWithStats(ctx context.Context, sh model.Share, m model.ShareMember, peer model.PairedDevice) (groupStats, error) {
	conn, addr, err := s.dialPaired(ctx, peer, m.Address, sh.PeerAddress)
	if err != nil {
		return groupStats{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	stopService := context.AfterFunc(s.ctx, func() { conn.Close() })
	defer stopService()
	conn.SetDeadline(time.Now().Add(sessionTimeout))
	s.touchPairedDevice(peer.ID, "", addr)
	f := protocol.NewFramer(conn)
	cfg := s.store.Config()
	if err := f.WriteJSON(protocol.Hello{Type: "hello", Operation: "group_sync", Protocol: model.ProtocolVersion, ShareID: sh.ID, DeviceID: cfg.DeviceID, DeviceName: cfg.DeviceName, ListenPort: s.listenPort}); err != nil {
		return groupStats{}, err
	}
	stats, err := s.groupSessionWithStats(ctx, f, sh, m, peer, true)
	if err == nil {
		s.touchPairedDevice(peer.ID, "", addr)
	}
	return stats, err
}

func (s *Service) receiveGroup(ctx context.Context, conn *tls.Conn, f *protocol.Framer, hello protocol.Hello) error {
	peer, err := s.requirePaired(conn, hello.DeviceID)
	if err != nil {
		return err
	}
	peerAddr := remoteAddress(conn.RemoteAddr(), hello.ListenPort)
	s.touchPairedDevice(peer.ID, hello.DeviceName, peerAddr)
	if _, ok := s.store.Share(hello.ShareID); !ok {
		return errors.New("此设备未获准同步这个文件夹")
	}
	lock := s.lockFor(hello.ShareID)
	if !lock.TryLock() {
		return ErrBusy
	}
	defer lock.Unlock()
	sh, ok := s.store.Share(hello.ShareID)
	m, member := shareMember(sh, peer.ID)
	if !ok || sh.LocalRole == "" || sh.State != "active" || !member || m.State != "active" || m.Legacy {
		return errors.New("此设备未获准同步这个文件夹")
	}
	hadSync := !s.Statuses()[sh.ID].LastSync.IsZero()
	conn.SetDeadline(time.Now().Add(sessionTimeout))
	stats, err := s.groupSessionWithStats(ctx, f, sh, m, peer, false)
	if err != nil {
		return s.syncFailed(sh.ID, err)
	}
	s.touchPairedDevice(peer.ID, hello.DeviceName, peerAddr)
	peerName := peer.Name
	if strings.TrimSpace(hello.DeviceName) != "" {
		peerName = strings.TrimSpace(hello.DeviceName)
	}
	s.updateStatus(sh.ID, func(st *model.RuntimeStatus) {
		st.State = "synced"
		st.LastSync = time.Now()
		st.FilesSent = stats.sent
		st.FilesReceived = stats.received
		st.Conflicts = stats.conflicts
		st.PeerName = peerName
		st.Message = "已与 " + peerName + " 同步"
	})
	if !hadSync || stats.changed() {
		s.log("success", sh.ID, formatGroupSummary("“"+sh.Name+"” 已与 "+peerName+" 同步", stats))
	}
	return nil
}

func groupObjects(records model.Revisions) map[string]model.Entry {
	objects := make(map[string]model.Entry)
	for _, r := range records {
		if r.Hash != "" {
			objects[r.Hash] = r.Entry
		}
	}
	return objects
}

func (s *Service) sendGroupObjects(ctx context.Context, f *protocol.Framer, records model.Revisions) (int, error) {
	request, err := readGroup(f, "group_need")
	if err != nil {
		return 0, err
	}
	offered := groupObjects(records)
	sent := 0
	for _, hash := range request.Need {
		entry, ok := offered[hash]
		if !ok {
			return sent, errors.New("请求的内容不在此文件夹公开的版本中")
		}
		delete(offered, hash)
		if err := ctx.Err(); err != nil {
			return sent, err
		}
		file, err := os.Open(s.store.ObjectPath(hash))
		if err != nil {
			return sent, err
		}
		err = f.CopyFrom(file, entry.Size)
		file.Close()
		if err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

func (s *Service) fetchGroupObjects(ctx context.Context, f *protocol.Framer, required, remote map[string]model.Entry) error {
	var need []string
	for hash := range required {
		_, err := os.Stat(s.store.ObjectPath(hash))
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, ok := remote[hash]; !ok {
			return errors.New("需要的文件版本暂不可用，请重新同步")
		}
		need = append(need, hash)
	}
	slices.Sort(need)
	if err := f.WriteJSON(groupFrame{Type: "group_need", Need: need}); err != nil {
		return err
	}
	for _, h := range need {
		if err := s.store.ReceiveGroupObject(ctx, remote[h], f.CopyTo); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) groupSession(ctx context.Context, f *protocol.Framer, sh model.Share, member model.ShareMember, peer model.PairedDevice, client bool) error {
	_, err := s.groupSessionWithStats(ctx, f, sh, member, peer, client)
	return err
}

func (s *Service) groupSessionWithStats(ctx context.Context, f *protocol.Framer, sh model.Share, member model.ShareMember, peer model.PairedDevice, client bool) (groupStats, error) {
	var stats groupStats
	ctx, volume, err := s.openVolume(ctx, sh, true)
	if err != nil {
		return stats, err
	}
	defer volume.dir.Close()
	state, err := s.checkedGroupState(sh)
	if err != nil {
		return stats, err
	}
	// Signal readiness only after reading our own journal. The peer can then
	// receive a validation error before it starts sending policy or file data.
	if client {
		if _, err := readGroup(f, "group_ready"); err != nil {
			return stats, err
		}
	} else if err := f.WriteJSON(groupFrame{Type: "group_ready"}); err != nil {
		return stats, err
	}
	self := s.store.Config()
	localRO, peerRO, err := s.groupPolicy(f, sh, member, client)
	if err != nil {
		return stats, err
	}
	manifest, err := volume.scan(ctx)
	if err != nil {
		return stats, err
	}
	files := revisionManifest(manifest)
	stateDirty := false
	// Remove unsupported pre-upgrade relay entries before any newly
	// encountered fork can accidentally legitimize a previously unknown ID.
	if len(state.Resolved) > 0 {
		prevResolved := state.Resolved
		state.Resolved, err = s.confirmedDecisions(sh, state, state.Resolved, false)
		if err != nil {
			return stats, err
		}
		if !slices.Equal(prevResolved, state.Resolved) {
			stateDirty = true
		}
	}
	obsChanged, err := observeGroupChanged(&state, files, sh.ReplicaID, !localRO)
	if err != nil {
		return stats, err
	}
	if obsChanged {
		stateDirty = true
	}
	if err = volume.check(); err != nil {
		return stats, err
	}
	if stateDirty {
		if err = s.store.SaveGroupState(sh.ReplicaID, state); err != nil {
			return stats, err
		}
	}
	if !localRO {
		if err = s.cacheObjects(volume, manifest); err != nil {
			return stats, err
		}
	}
	offer := state.Records
	var resolutions []string
	if localRO {
		offer = nil
	} else {
		resolutions, err = s.groupResolvedIDs(sh, state)
		if err != nil {
			return stats, err
		}
	}
	send := func() error {
		if err := volume.check(); err != nil {
			return err
		}
		return f.WriteJSON(groupFrame{Type: "group_offer", Records: offer, Resolved: resolutions})
	}
	if client {
		if err = send(); err != nil {
			return stats, err
		}
	}
	frame, err := readGroup(f, "group_offer")
	if err != nil {
		return stats, err
	}
	if err = validateGroupDecisions(frame.Resolved, peerRO); err != nil {
		return stats, err
	}
	if err = validateGroupOffer(sh.ID, frame.Records, peerRO); err != nil {
		return stats, err
	}
	if !client {
		if err = send(); err != nil {
			return stats, err
		}
	}
	var desired model.Revisions
	var conflicts []model.PlanConflict
	switch {
	case localRO:
		for n, r := range frame.Records {
			r.Forks = followerForks(state.Records[n], r)
			frame.Records[n] = r
		}
		desired = frame.Records
		if desired == nil {
			desired = make(model.Revisions)
		}
	case peerRO:
		desired = state.Records
	default:
		desired, conflicts, err = mergeGroup(sh.ID, state.Records, frame.Records)
		if err != nil {
			return stats, err
		}
	}
	if err = validateGroupOffer(sh.ID, desired, false); err != nil {
		return stats, err
	}
	stats.conflicts = len(conflicts)
	required := make(map[string]model.Entry)
	expected := make(map[string]string, len(files))
	for n, e := range files {
		expected[n] = e.Hash
	}
	for n, rev := range desired {
		// A follower may keep a private divergence until its upstream publishes
		// a new revision. Private files are never advertised or requested.
		prior := state.Records[n]
		if localRO && prior.Hash == rev.Hash {
			continue
		}
		if rev.Hash == "" {
			delete(expected, n)
		} else {
			expected[n] = rev.Hash
			if files[n].Hash != rev.Hash {
				required[rev.Hash] = rev.Entry
			}
		}
	}
	fetch := func() error { return s.fetchGroupObjects(ctx, f, required, groupObjects(frame.Records)) }
	if client {
		if err = fetch(); err == nil {
			stats.sent, err = s.sendGroupObjects(ctx, f, offer)
		}
	} else {
		if stats.sent, err = s.sendGroupObjects(ctx, f, offer); err == nil {
			err = fetch()
		}
	}
	if err != nil {
		return stats, err
	}

	if err := volume.check(); err != nil {
		return stats, err
	}
	orderedDesired := revisionPaths(desired)
	needApply := false
	for _, name := range orderedDesired {
		_, wantExists := expected[name]
		haveHash := files[name].Hash
		if (!wantExists && haveHash != "") || (expected[name] != "" && haveHash != expected[name]) {
			needApply = true
			break
		}
	}
	var final []model.Entry
	if needApply {
		state.Pending = desired
		if err = s.store.SaveGroupState(sh.ReplicaID, state); err != nil {
			return stats, err
		}
		history := filepath.Join(s.store.Dir(), "history", sh.ID)
		for _, name := range orderedDesired {
			if _, exists := expected[name]; !exists && files[name].Hash != "" {
				if err = syncer.DeletePlannedFile(ctx, sh.Path, name, history, files[name].Hash); err != nil {
					return stats, err
				}
				stats.deleted++
			}
		}
		for _, name := range orderedDesired {
			hash := expected[name]
			if hash == "" || files[name].Hash == hash {
				continue
			}
			e := desired[name].Entry
			file, err := os.Open(s.store.ObjectPath(hash))
			if err != nil {
				return stats, err
			}
			info, err := file.Stat()
			if err != nil {
				file.Close()
				return stats, err
			}
			e.Size = info.Size()
			err = syncer.InstallPlannedContent(ctx, sh.Path, history, e, files[name].Hash, func(dst io.Writer, n int64) error { _, err := io.CopyN(dst, file, n); return err })
			file.Close()
			if err != nil {
				return stats, err
			}
			stats.received++
		}
		final, err = volume.scan(ctx)
		if err != nil {
			return stats, err
		}
	} else {
		final = manifest
	}
	if len(final) != len(expected) {
		return stats, errors.New("同步期间目录有新变化，请重新同步")
	}
	for _, e := range final {
		if expected[e.Path] != e.Hash {
			return stats, fmt.Errorf("同步期间文件有变化：%s", e.Path)
		}
	}
	for _, entry := range final {
		if rev, ok := desired[entry.Path]; ok && rev.Hash == entry.Hash && rev.Size != entry.Size {
			rev.Size = entry.Size
			desired[entry.Path] = rev
		}
	}
	if err = s.saveGroupConflicts(sh, conflicts, model.PairedDevice{ID: self.DeviceID, Name: self.DeviceName}, peer); err != nil {
		return stats, err
	}
	if err := volume.check(); err != nil {
		return stats, err
	}
	recordsChanged := !revisionsEqual(state.Records, desired)
	state.Records = desired
	state.Pending = nil
	if needApply || recordsChanged {
		if err = s.store.SaveGroupState(sh.ReplicaID, state); err != nil {
			return stats, err
		}
	}
	if err = s.store.SaveBaseline(sh.ID, peer.ID, final); err != nil {
		return stats, err
	}
	if client {
		if err = f.WriteJSON(groupFrame{Type: "group_applied"}); err != nil {
			return stats, err
		}
		if _, err = readGroup(f, "group_done"); err != nil {
			return stats, err
		}
	} else {
		if _, err = readGroup(f, "group_applied"); err != nil {
			return stats, err
		}
	}
	if !client {
		if err = f.WriteJSON(groupFrame{Type: "group_done"}); err != nil {
			return stats, err
		}
	}
	if !localRO {
		if err = s.autoResolveConflicts(sh.ID, final); err != nil {
			return stats, err
		}
	}
	if err = s.commitGroupDecisions(sh, state, frame.Resolved); err != nil {
		return stats, err
	}
	// The peer must finish its durable status update before the caller reports
	// success, even when no file content was transferred for a keep decision.
	if client {
		if err = f.WriteJSON(groupFrame{Type: "group_committed"}); err != nil {
			return stats, err
		}
		_, err = readGroup(f, "group_committed")
		return stats, err
	}
	if _, err = readGroup(f, "group_committed"); err != nil {
		return stats, err
	}
	return stats, f.WriteJSON(groupFrame{Type: "group_committed"})
}
