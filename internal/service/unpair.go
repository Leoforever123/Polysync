package service

import (
	"errors"
	"fmt"
	"net/http"

	"polysync/internal/model"
)

var errUnpairBusy = errors.New("仍有设备操作或文件任务正在进行，请完成或取消任务后重试")

// UnpairDevice revokes local trust only. No network connection to the peer is
// needed, and no files, historical versions or transfer records are deleted.
func (s *Service) UnpairDevice(id string) error {
	_, _, _, err := s.unpairDevice(id)
	return err
}

func (s *Service) unpairDevice(id string) (deviceName string, disabled, remaining int, err error) {
	// Control operations can persist trust, invitations or share configuration.
	// TryLock avoids waiting behind a stalled peer while holding the HTTP request.
	if !s.peerControlMu.TryLock() {
		return "", 0, 0, errUnpairBusy
	}
	defer s.peerControlMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updating || s.ctx.Err() != nil {
		return "", 0, 0, errors.New("应用正在退出或安装更新，请稍后再试")
	}
	// Admission uses the same mutex, so no authenticated operation can start
	// between this check and the durable removal of the pinned identity.
	if s.activeSync > 0 || s.activeTransferWork > 0 {
		return "", 0, 0, errUnpairBusy
	}
	s.transfers.mu.Lock()
	defer s.transfers.mu.Unlock()
	for _, task := range s.transfers.tasks {
		if task.PeerID == id && transferActive(task.State) {
			return "", 0, 0, errUnpairBusy
		}
	}
	if dev, ok := s.store.PairedDevice(id); ok {
		deviceName = dev.Name
	}
	affected := make(map[string]bool)
	for _, share := range s.store.Config().Shares {
		if share.State == "unpaired" {
			continue
		}
		if share.PeerDeviceID == id {
			affected[share.ID] = true
			continue
		}
		for _, member := range share.Members {
			if member.DeviceID == id && member.State != "unpaired" {
				affected[share.ID] = true
				break
			}
		}
	}
	if err := s.store.RemovePairedDevice(id); err != nil {
		return "", 0, 0, err
	}
	for key, invitation := range s.shareInvitations {
		if invitation.DeviceID == id {
			delete(s.shareInvitations, key)
		}
	}
	for key, pending := range s.pairingRequests {
		if pending.Request.DeviceID == id {
			delete(s.pairingRequests, key)
		}
	}
	for key, pending := range s.outboundPairs {
		if pending.DeviceID == id {
			delete(s.outboundPairs, key)
		}
	}
	for _, share := range s.store.Config().Shares {
		if !affected[share.ID] {
			continue
		}
		if share.State == "unpaired" {
			disabled++
			s.statuses[share.ID] = model.RuntimeStatus{ShareID: share.ID, State: "idle", Message: "已取消配对 · 本地文件保留"}
		} else if share.State == "active" {
			remaining++
		}
	}
	return deviceName, disabled, remaining, nil
}

func (s *Service) handleUnpairDevice(w http.ResponseWriter, r *http.Request) {
	name, disabled, remaining, err := s.unpairDevice(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, http.StatusConflict, err)
		return
	}
	label := "已取消设备配对"
	if name != "" {
		label = "已取消与 “" + name + "” 的配对"
	}
	switch {
	case disabled > 0 && remaining > 0:
		s.log("info", "", fmt.Sprintf("%s，%d 个同步文件夹已停用，其余 %d 个多设备文件夹继续同步，本地文件与历史记录保留", label, disabled, remaining))
	case disabled > 0:
		s.log("info", "", fmt.Sprintf("%s，%d 个关联同步已停用，本地文件与历史记录保留", label, disabled))
	case remaining > 0:
		s.log("info", "", fmt.Sprintf("%s，%d 个多设备文件夹将继续与其他设备同步，本地文件与历史记录保留", label, remaining))
	default:
		s.log("info", "", label+"，本地文件与历史记录保留")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
