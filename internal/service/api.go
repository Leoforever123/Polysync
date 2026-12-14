package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"polysync/internal/model"
	"polysync/internal/rootidentity"
	"polysync/internal/store"
	"polysync/internal/webui"
)

type shareRequest struct {
	Name            string            `json:"name"`
	Path            string            `json:"path"`
	PeerAddress     string            `json:"peerAddress"`
	MemberAddresses map[string]string `json:"memberAddresses,omitempty"`
	PairCode        string            `json:"pairCode"`
	AutoSync        bool              `json:"autoSync"`
	IntervalSeconds int               `json:"intervalSeconds"`
}

type conflictView struct {
	model.Conflict
	ShareName string `json:"shareName,omitempty"`
}

type shareView struct {
	LocalRole       string              `json:"localRole,omitempty"`
	Members         []model.ShareMember `json:"members,omitempty"`
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Path            string              `json:"path"`
	PeerAddress     string              `json:"peerAddress,omitempty"`
	AutoSync        bool                `json:"autoSync"`
	IntervalSeconds int                 `json:"intervalSeconds"`
	PairCode        string              `json:"pairCode"`
	Status          model.RuntimeStatus `json:"status"`
	PeerDeviceID    string              `json:"peerDeviceId,omitempty"`
	State           string              `json:"state"`
}

type pairedDeviceView struct {
	model.PairedDevice
	Online bool `json:"online"`
}

type statusDeviceView struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	ListenPort int      `json:"listenPort"`
	Addresses  []string `json:"addresses"`
	Platform   string   `json:"platform"`
}

type statusResponse struct {
	Device           statusDeviceView        `json:"device"`
	Shares           []shareView             `json:"shares"`
	Activities       []model.Activity        `json:"activities"`
	ProtocolVersion  int                     `json:"protocolVersion"`
	TrayEnabled      bool                    `json:"trayEnabled"`
	NearbyDevices    []model.NearbyDevice    `json:"nearbyDevices"`
	PairedDevices    []pairedDeviceView      `json:"pairedDevices"`
	PairingRequests  []model.PairingRequest  `json:"pairingRequests"`
	ShareInvitations []model.ShareInvitation `json:"shareInvitations"`
	Conflicts        []conflictView          `json:"conflicts"`
}

var jsonBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	s.transferRoutes(mux)
	if s.updater != nil {
		s.updater.Routes(mux)
	}
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/pair/start", s.handleStartPairing)
	mux.HandleFunc("POST /api/pair/confirm", s.handleConfirmPairing)
	mux.HandleFunc("POST /api/pair/requests/{id}/approve", s.handleApprovePairing)
	mux.HandleFunc("DELETE /api/pair/requests/{id}", s.handleRejectPairing)
	mux.HandleFunc("DELETE /api/paired-devices/{id}", s.handleUnpairDevice)
	mux.HandleFunc("POST /api/shares/invite", s.handleInviteShare)
	mux.HandleFunc("POST /api/shares/{id}/members", s.handleAddGroupMember)
	mux.HandleFunc("DELETE /api/shares/{id}/members/{device}", s.handleGroupMemberChange)
	mux.HandleFunc("PUT /api/shares/{id}/members/{device}", s.handleGroupMemberChange)
	mux.HandleFunc("GET /api/shares/{id}/writeback-preview", s.handleWriteBack)
	mux.HandleFunc("POST /api/shares/{id}/writeback-confirm", s.handleWriteBack)
	mux.HandleFunc("POST /api/share-invitations/{id}/accept", s.handleAcceptInvitation)
	mux.HandleFunc("DELETE /api/share-invitations/{id}", s.handleRejectInvitation)
	mux.HandleFunc("GET /api/conflicts/{id}", s.handleConflictContent)
	mux.HandleFunc("POST /api/conflicts/{id}/resolve", s.handleResolveConflict)
	mux.HandleFunc("POST /api/shares", s.handleCreateShare)
	mux.HandleFunc("PUT /api/shares/{id}", s.handleUpdateShare)
	mux.HandleFunc("DELETE /api/shares/{id}", s.handleDeleteShare)
	mux.HandleFunc("POST /api/shares/{id}/sync", s.handleSyncShare)
	mux.HandleFunc("POST /api/shares/{id}/open", s.handleOpenShare)
	mux.HandleFunc("PUT /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/pick-folder", s.handlePickFolder)
	mux.Handle("/", webui.Handler())
	return securityHeaders(mux)
}

func (s *Service) handleStatus(writer http.ResponseWriter, request *http.Request) {
	s.mu.RLock()
	trayEnabled := s.trayEnabled
	s.mu.RUnlock()
	config := s.store.Config()
	statuses := s.Statuses()
	nearby := s.nearbyDevices(config.PairedDevices)
	online := make(map[string]bool, len(nearby))
	for _, device := range nearby {
		online[device.ID] = device.Online
	}
	pairedDevices := make([]pairedDeviceView, 0, len(config.PairedDevices))
	for _, device := range config.PairedDevices {
		pairedDevices = append(pairedDevices, pairedDeviceView{PairedDevice: device, Online: online[device.ID] || time.Since(device.LastSeen) < 90*time.Second})
	}
	conflicts, err := s.store.Conflicts()
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, fmt.Errorf("冲突记录读取失败，状态不完整：%w", err))
		return
	}
	shares := make([]shareView, 0, len(config.Shares))
	shareNames := make(map[string]string, len(config.Shares))
	for _, share := range config.Shares {
		shareNames[share.ID] = share.Name
		shares = append(shares, shareView{
			ID: share.ID, Name: share.Name, Path: share.Path, PeerAddress: share.PeerAddress,
			AutoSync: share.AutoSync, IntervalSeconds: share.IntervalSeconds,
			LocalRole: share.LocalRole, Members: share.Members, PairCode: encodePairCode(share), Status: statuses[share.ID], PeerDeviceID: share.PeerDeviceID, State: share.State,
		})
	}
	conflictViews := make([]conflictView, 0, len(conflicts))
	for _, conflict := range conflicts {
		conflictViews = append(conflictViews, conflictView{Conflict: conflict, ShareName: shareNames[conflict.ShareID]})
	}
	writeJSONCached(writer, request, statusResponse{
		Device: statusDeviceView{
			ID: config.DeviceID, Name: config.DeviceName, ListenPort: s.listenPort,
			Addresses: s.localAddresses(), Platform: runtime.GOOS,
		},
		Shares:           shares,
		Activities:       s.Activities(),
		ProtocolVersion:  model.ProtocolVersion,
		TrayEnabled:      trayEnabled,
		NearbyDevices:    nearby,
		PairedDevices:    pairedDevices,
		PairingRequests:  s.PairingRequests(),
		ShareInvitations: s.ShareInvitations(),
		Conflicts:        conflictViews,
	})
}

func (s *Service) handleStartPairing(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		DeviceID string `json:"deviceId"`
		Address  string `json:"address"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	sessionID, err := s.StartPairing(request.Context(), input.DeviceID, input.Address)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	payload := map[string]any{"sessionId": sessionID}
	if name, expiresAt, ok := s.outboundPairMeta(sessionID); ok {
		payload["deviceName"] = name
		payload["expiresAt"] = expiresAt
	}
	writeJSON(writer, http.StatusAccepted, payload)
}

func (s *Service) handleConfirmPairing(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		SessionID string `json:"sessionId"`
		Code      string `json:"code"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if err := s.ConfirmPairing(request.Context(), input.SessionID, strings.TrimSpace(input.Code)); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleApprovePairing(writer http.ResponseWriter, request *http.Request) {
	if err := s.ApprovePairingRequest(request.PathValue("id")); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleRejectPairing(writer http.ResponseWriter, request *http.Request) {
	s.RejectPairingRequest(request.PathValue("id"))
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleInviteShare(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		Role            string `json:"role"`
		AllowWriteBack  bool   `json:"allowWriteBack"`
		DeviceID        string `json:"deviceId"`
		Name            string `json:"name"`
		Path            string `json:"path"`
		AutoSync        bool   `json:"autoSync"`
		IntervalSeconds int    `json:"intervalSeconds"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	path, err := s.preparePath(input.Path, "")
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = filepath.Base(path)
	}
	if input.Role != "" {
		share, err := s.inviteGroup(request.Context(), model.Share{Name: name, Path: path, AutoSync: input.AutoSync, IntervalSeconds: normalizedInterval(input.IntervalSeconds)}, memberInput{DeviceID: input.DeviceID, Role: input.Role, AllowWriteBack: input.AllowWriteBack}, true)
		if err != nil {
			writeJSON(writer, http.StatusConflict, map[string]any{"id": share.ID, "error": err.Error()})
			return
		}
		writeJSON(writer, http.StatusCreated, map[string]any{"id": share.ID})
		return
	}
	share, err := s.InviteShare(request.Context(), input.DeviceID, name, path, input.AutoSync, normalizedInterval(input.IntervalSeconds))
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"id": share.ID})
}

func (s *Service) handleAcceptInvitation(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		Path            string `json:"path"`
		AutoSync        bool   `json:"autoSync"`
		IntervalSeconds int    `json:"intervalSeconds"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	s.mu.RLock()
	inv := s.shareInvitations[request.PathValue("id")]
	s.mu.RUnlock()
	exceptID := ""
	if inv.Role != "" {
		exceptID = inv.ShareID
		if existing, ok := s.store.Share(inv.ShareID); ok {
			input.Path = existing.Path
		}
	}
	path, err := s.preparePath(input.Path, exceptID)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	share, err := s.AcceptShareInvitation(request.Context(), request.PathValue("id"), path, input.AutoSync, normalizedInterval(input.IntervalSeconds))
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"id": share.ID})
}

func (s *Service) handleRejectInvitation(writer http.ResponseWriter, request *http.Request) {
	if err := s.RejectShareInvitation(request.PathValue("id")); err != nil {
		writeAPIError(writer, http.StatusNotFound, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleConflictContent(writer http.ResponseWriter, request *http.Request) {
	content, err := s.ConflictContent(request.PathValue("id"))
	if err != nil {
		writeAPIError(writer, http.StatusNotFound, err)
		return
	}
	writeJSON(writer, http.StatusOK, content)
}

func (s *Service) handleResolveConflict(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		Choice  string `json:"choice"`
		Content string `json:"content"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if err := s.ResolveConflict(request.Context(), request.PathValue("id"), input.Choice, input.Content); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleCreateShare(writer http.ResponseWriter, request *http.Request) {
	var input shareRequest
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	path, err := s.preparePath(input.Path, "")
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	interval := normalizedInterval(input.IntervalSeconds)
	share := model.Share{
		ID: store.RandomID(), Secret: store.RandomSecret(), Name: strings.TrimSpace(input.Name), Path: path,
		PeerAddress: strings.TrimSpace(input.PeerAddress), State: "legacy", AutoSync: input.AutoSync, IntervalSeconds: interval,
	}
	if input.PairCode != "" {
		pair, err := decodePairCode(input.PairCode)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		share.ID = pair.ShareID
		share.Secret = pair.Secret
		if share.Name == "" {
			share.Name = pair.Name
		}
		if share.PeerAddress == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("加入同步时必须填写对端地址"))
			return
		}
	}
	if share.Name == "" {
		share.Name = filepath.Base(path)
	}
	if err := validatePeerAddress(share.PeerAddress); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if err := s.saveTransferAwareShare(share, false); err != nil {
		writeAPIError(writer, http.StatusConflict, err)
		return
	}
	s.RegisterShare(share.ID)
	s.log("info", share.ID, "已添加同步文件夹 “"+share.Name+"”")
	writeJSON(writer, http.StatusCreated, map[string]any{"id": share.ID, "pairCode": encodePairCode(share)})
}

func (s *Service) handleUpdateShare(writer http.ResponseWriter, request *http.Request) {
	s.peerControlMu.RLock()
	defer s.peerControlMu.RUnlock()
	id := request.PathValue("id")
	lock := s.lockFor(id)
	if !lock.TryLock() {
		writeAPIError(writer, http.StatusConflict, ErrBusy)
		return
	}
	defer lock.Unlock()
	share, exists := s.store.Share(id)
	if !exists {
		writeAPIError(writer, http.StatusNotFound, errors.New("同步文件夹不存在"))
		return
	}
	var input shareRequest
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	path, err := s.preparePath(input.Path, id)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if err := validatePeerAddress(input.PeerAddress); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	updatedPeerAddresses := make(map[string]string)
	if len(input.MemberAddresses) > 0 {
		for _, addr := range input.MemberAddresses {
			if err := validatePeerAddress(addr); err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		}
		share.Members = slices.Clone(share.Members)
		for i, member := range share.Members {
			if raw, exists := input.MemberAddresses[member.DeviceID]; exists {
				trimmed := strings.TrimSpace(raw)
				share.Members[i].Address = trimmed
				if trimmed != "" {
					updatedPeerAddresses[member.DeviceID] = trimmed
				}
			}
		}
		share.RefreshMembers()
	} else {
		trimmedPeer := strings.TrimSpace(input.PeerAddress)
		if len(share.Members) > 0 && trimmedPeer != share.PeerAddress {
			share.Members = slices.Clone(share.Members)
			matched := false
			for i, member := range share.Members {
				if member.DeviceID == share.PeerDeviceID {
					share.Members[i].Address = trimmedPeer
					if trimmedPeer != "" {
						updatedPeerAddresses[member.DeviceID] = trimmedPeer
					}
					matched = true
					break
				}
			}
			if !matched && len(share.Members) == 1 {
				share.Members[0].Address = trimmedPeer
				if trimmedPeer != "" {
					updatedPeerAddresses[share.Members[0].DeviceID] = trimmedPeer
				}
			}
			share.RefreshMembers()
		} else {
			share.PeerAddress = trimmedPeer
			if trimmedPeer != "" && share.PeerDeviceID != "" {
				updatedPeerAddresses[share.PeerDeviceID] = trimmedPeer
			}
		}
	}
	share.Name = strings.TrimSpace(input.Name)
	if share.Name == "" {
		share.Name = filepath.Base(path)
	}
	share.Path = path
	share.AutoSync = input.AutoSync
	if share.State == "unpaired" {
		share.AutoSync = false
	}
	share.IntervalSeconds = normalizedInterval(input.IntervalSeconds)
	if err := s.saveTransferAwareShare(share, true); err != nil {
		writeAPIError(writer, http.StatusInternalServerError, err)
		return
	}
	for devID, addr := range updatedPeerAddresses {
		if device, ok := s.store.PairedDevice(devID); ok {
			device.Addresses = prependAddress(device.Addresses, addr)
			_ = s.store.SavePairedDevice(device)
		}
	}
	s.log("info", share.ID, "已更新同步设置")
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleDeleteShare(writer http.ResponseWriter, request *http.Request) {
	id := request.PathValue("id")
	if !s.peerControlMu.TryLock() {
		writeAPIError(writer, http.StatusConflict, ErrBusy)
		return
	}
	defer s.peerControlMu.Unlock()
	lock := s.lockFor(id)
	if !lock.TryLock() {
		writeAPIError(writer, http.StatusConflict, ErrBusy)
		return
	}
	defer lock.Unlock()
	share, exists := s.store.Share(id)
	if !exists {
		writeAPIError(writer, http.StatusNotFound, errors.New("同步文件夹不存在"))
		return
	}
	if err := s.store.DeleteShare(id); err != nil {
		writeAPIError(writer, http.StatusInternalServerError, err)
		return
	}
	s.RemoveShare(id)
	s.log("info", "", "已移除同步配置 “"+share.Name+"”；本地文件未被删除")
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleSyncShare(writer http.ResponseWriter, request *http.Request) {
	id := request.PathValue("id")
	share, exists := s.store.Share(id)
	if !exists {
		writeAPIError(writer, http.StatusNotFound, errors.New("同步文件夹不存在"))
		return
	}
	if share.State != "active" || share.PeerDeviceID == "" {
		writeAPIError(writer, http.StatusBadRequest, errors.New("同步空间尚未被已配对设备接受"))
		return
	}
	lock := s.lockFor(id)
	if !lock.TryLock() {
		writeAPIError(writer, http.StatusConflict, ErrBusy)
		return
	}
	share, exists = s.store.Share(id)
	if !exists || share.State != "active" {
		lock.Unlock()
		writeAPIError(writer, 409, errors.New("同步文件夹已变更"))
		return
	}
	if err := s.checkLocalRoot(request.Context(), share, true); err != nil {
		lock.Unlock()
		writeAPIError(writer, http.StatusConflict, err)
		return
	}
	if err := s.beginSyncWork(); err != nil {
		lock.Unlock()
		writeAPIError(writer, http.StatusConflict, err)
		return
	}
	go func() {
		defer s.endSyncWork()
		defer lock.Unlock()
		_ = s.syncShareLocked(s.ctx, share, true)
	}()
	writeJSON(writer, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Service) handleSettings(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		DeviceName string `json:"deviceName"`
	}
	if err := readJSON(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if err := s.store.SetDeviceName(input.DeviceName); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleOpenShare(writer http.ResponseWriter, request *http.Request) {
	share, exists := s.store.Share(request.PathValue("id"))
	if !exists {
		writeAPIError(writer, http.StatusNotFound, errors.New("同步文件夹不存在"))
		return
	}
	if err := openDirectory(share.Path); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handlePickFolder(writer http.ResponseWriter, request *http.Request) {
	path, cancelled, err := pickFolder(request.Context())
	if err != nil {
		writeAPIError(writer, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"path": path, "cancelled": cancelled})
}

// Settings retain the configured location even while the last path components
// are absent. Existing ancestors can have multiple spellings (macOS /var,
// Windows short names). Compare those directories without recreating them.
func sameConfiguredPath(saved, input string) bool {
	for {
		if rel, err := filepath.Rel(saved, input); err == nil && rel == "." {
			return true
		}
		left, le := os.Stat(saved)
		right, re := os.Stat(input)
		if le == nil && re == nil {
			return os.SameFile(left, right)
		}
		if !(os.IsNotExist(le) && os.IsNotExist(re)) || filepath.Base(saved) != filepath.Base(input) {
			return false
		}
		l, r := filepath.Dir(saved), filepath.Dir(input)
		if l == saved || r == input {
			return false
		}
		saved, input = l, r
	}
}

func (s *Service) preparePath(input, exceptID string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("请选择本地文件夹")
	}
	absolute, err := filepath.Abs(input)
	if err != nil {
		return "", err
	}
	if sh, ok := s.store.Share(exceptID); ok {
		if sameConfiguredPath(sh.Path, absolute) {
			return sh.Path, nil
		}
		// A moved sync directory must carry its original marker. A fresh
		// folder needs a new invitation and starts with a new baseline.
		if sh.RootID == "" || sh.LocalRole != "" {
			return "", errors.New("更换同步目录请新建文件夹邀请")
		}
		if err := rootidentity.Check(absolute, sh.RootID); err != nil {
			return "", errors.New("此位置不是原同步文件夹，更换目录请新建文件夹邀请")
		}
	} else if err := os.MkdirAll(absolute, 0o755); err != nil {
		return "", fmt.Errorf("无法创建文件夹: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return "", errors.New("路径不是可访问的文件夹")
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	for _, existing := range s.store.Config().Shares {
		if existing.ID == exceptID {
			continue
		}
		if pathsOverlap(absolute, existing.Path) {
			return "", fmt.Errorf("不能与已有同步文件夹 “%s” 重叠", existing.Name)
		}
	}
	inbox := s.transfers.Settings().Directory
	if actual, err := filepath.EvalSymlinks(inbox); err == nil {
		inbox = actual
	}
	if pathsOverlap(absolute, inbox) {
		return "", errors.New("同步文件夹不能与随传暂存目录重叠")
	}
	return filepath.Clean(absolute), nil
}

func normalizedInterval(value int) int {
	if value < 5 {
		return 30
	}
	if value > 86400 {
		return 86400
	}
	return value
}

func pathsOverlap(left, right string) bool {
	canonical := func(path string) string {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return filepath.Clean(path)
		}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = resolved
		}
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return strings.ToLower(absolute)
		}
		return absolute
	}
	left, right = canonical(left), canonical(right)
	contains := func(root, candidate string) bool {
		relative, err := filepath.Rel(root, candidate)
		return err == nil && filepath.IsLocal(relative)
	}
	return contains(left, right) || contains(right, left)
}

func encodePairCode(share model.Share) string {
	data, _ := json.Marshal(model.PairCode{Version: model.ProtocolVersion, ShareID: share.ID, Secret: share.Secret, Name: share.Name})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodePairCode(code string) (model.PairCode, error) {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(code))
	if err != nil {
		return model.PairCode{}, errors.New("同步码格式无效")
	}
	var pair model.PairCode
	if err := json.Unmarshal(data, &pair); err != nil || pair.Version != model.ProtocolVersion || pair.ShareID == "" || len(pair.Secret) < 32 {
		return model.PairCode{}, errors.New("同步码无效或版本不兼容")
	}
	return pair, nil
}

func validatePeerAddress(address string) error {
	address = strings.TrimSpace(address)
	if address == "" {
		return nil
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return errors.New("对端地址应为 IP:端口，例如 192.168.1.20:45123")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("对端端口无效")
	}
	return nil
}

func isVirtualInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"docker", "veth", "br-", "virbr", "tailscale", "wg", "tun", "tap", "utun", "vmnet", "vboxnet", "cni", "flannel", "podman", "wsl", "zt", "ham", "vethernet"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.Contains(lower, "virtual") || strings.Contains(lower, "loopback")
}

func (s *Service) localAddresses() []string {
	if s.listener != nil {
		if addr, ok := s.listener.Addr().(*net.TCPAddr); ok && !addr.IP.IsUnspecified() {
			return []string{addr.String()}
		}
	}
	port := s.listenPort
	now := time.Now()
	s.localAddrMu.Lock()
	if port == s.cachedLocalPort && now.Before(s.cachedLocalUntil) && len(s.cachedLocalAddrs) > 0 {
		cached := slices.Clone(s.cachedLocalAddrs)
		s.localAddrMu.Unlock()
		return cached
	}
	s.localAddrMu.Unlock()

	var primary, secondary []string
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		virtual := isVirtualInterface(iface.Name)
		items, _ := iface.Addrs()
		for _, item := range items {
			var ip net.IP
			switch value := item.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.To4() == nil {
				continue
			}
			formatted := net.JoinHostPort(ip.String(), strconv.Itoa(port))
			if virtual {
				if !slices.Contains(secondary, formatted) {
					secondary = append(secondary, formatted)
				}
			} else if !slices.Contains(primary, formatted) {
				primary = append(primary, formatted)
			}
		}
	}
	addresses := make([]string, 0, len(primary)+len(secondary)+1)
	addresses = append(addresses, primary...)
	for _, addr := range secondary {
		if !slices.Contains(addresses, addr) {
			addresses = append(addresses, addr)
		}
	}
	addresses = append(addresses, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))

	s.localAddrMu.Lock()
	s.cachedLocalPort = port
	s.cachedLocalUntil = now.Add(5 * time.Second)
	s.cachedLocalAddrs = slices.Clone(addresses)
	s.localAddrMu.Unlock()
	return addresses
}

func pickFolder(ctx context.Context) (string, bool, error) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		script := `Add-Type -AssemblyName System.Windows.Forms; $d = New-Object System.Windows.Forms.FolderBrowserDialog; if ($d.ShowDialog() -eq 'OK') { [Console]::OutputEncoding = [Text.Encoding]::UTF8; Write-Output $d.SelectedPath }`
		command = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-Command", script)
		hideTransferHost(command)
	case "darwin":
		command = exec.CommandContext(ctx, "osascript", "-e", `try
return POSIX path of (choose folder with prompt "选择同步文件夹")
on error number -128
return ""
end try`)
	default:
		if _, err := exec.LookPath("zenity"); err == nil {
			command = exec.CommandContext(ctx, "zenity", "--file-selection", "--directory", "--title=选择同步文件夹")
		} else if _, err := exec.LookPath("kdialog"); err == nil {
			command = exec.CommandContext(ctx, "kdialog", "--getexistingdirectory", ".")
		} else {
			return "", false, errors.New("未找到系统文件夹选择器，请直接输入绝对路径")
		}
	}
	output, err := command.Output()
	if err != nil {
		var exit *exec.ExitError
		if runtime.GOOS == "linux" && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", true, nil
		}
		if ctx.Err() != nil {
			return "", true, nil
		}
		return "", false, errors.New("无法打开系统文件夹选择器，请直接输入绝对路径")
	}
	path := strings.TrimSpace(string(output))
	if path == "" {
		return "", true, nil
	}
	return path, false, nil
}

func readJSON(request *http.Request, target any) error {
	defer request.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(nil, request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("请求数据格式无效")
	}
	return nil
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

func writeJSONCached(writer http.ResponseWriter, request *http.Request, value any) {
	buf := jsonBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			buf.Reset()
			jsonBufferPool.Put(buf)
		}
	}()
	if err := json.NewEncoder(buf).Encode(value); err != nil {
		writeAPIError(writer, http.StatusInternalServerError, err)
		return
	}
	data := buf.Bytes()
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	sum := sha256.Sum256(data)
	var etagBuf [26]byte
	etagBuf[0] = '"'
	hex.Encode(etagBuf[1:25], sum[:12])
	etagBuf[25] = '"'
	etag := string(etagBuf[:])
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("ETag", etag)
	if request != nil && matchesIfNoneMatch(request.Header.Get("If-None-Match"), etag) {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(data)
}

func matchesIfNoneMatch(header, target string) bool {
	if header == "" {
		return false
	}
	for part := range strings.SplitSeq(header, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" || candidate == target || strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}
	return false
}

func writeAPIError(writer http.ResponseWriter, status int, err error) {
	writeJSON(writer, status, map[string]any{"error": err.Error()})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("X-Frame-Options", "DENY")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		writer.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'")
		if request.Method != http.MethodGet && request.Method != http.MethodHead && !sameOrigin(request) {
			writeAPIError(writer, http.StatusForbidden, errors.New("拒绝跨站请求"))
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func sameOrigin(request *http.Request) bool {
	origin := request.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && strings.EqualFold(parsed.Host, request.Host)
}

var _ = time.Second
