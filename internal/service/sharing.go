package service

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"strings"
	"time"

	"polysync/internal/model"
	"polysync/internal/protocol"
	"polysync/internal/store"
)

func (s *Service) ShareInvitations() []model.ShareInvitation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]model.ShareInvitation, 0, len(s.shareInvitations))
	for _, invitation := range s.shareInvitations {
		result = append(result, invitation)
	}
	slices.SortFunc(result, func(a, b model.ShareInvitation) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Compare(b.CreatedAt)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return result
}

func (s *Service) RejectShareInvitation(invitationID string) error {
	s.peerControlMu.RLock()
	defer s.peerControlMu.RUnlock()
	s.mu.Lock()
	invitation, exists := s.shareInvitations[invitationID]
	if !exists {
		s.mu.Unlock()
		return errors.New("同步邀请不存在")
	}
	if err := s.store.RemoveShareInvitation(invitationID); err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.shareInvitations, invitationID)
	s.mu.Unlock()
	s.log("info", "", "已忽略来自 “"+invitation.DeviceName+"” 的同步邀请 “"+invitation.Name+"”")
	return nil
}

func (s *Service) InviteShare(ctx context.Context, deviceID, name, path string, auto bool, interval int) (model.Share, error) {
	s.peerControlMu.RLock()
	defer s.peerControlMu.RUnlock()
	device, paired := s.store.PairedDevice(deviceID)
	if !paired {
		return model.Share{}, errors.New("只能邀请已配对设备")
	}
	address := s.bestDeviceAddress(device)
	if address == "" {
		return model.Share{}, errors.New("配对设备当前没有可用地址")
	}
	share := model.Share{ID: store.RandomID(), Name: name, Path: path, PeerDeviceID: deviceID, PeerAddress: address, State: "pending", AutoSync: auto, IntervalSeconds: interval}
	if err := s.saveTransferAwareShare(share, false); err != nil {
		return model.Share{}, err
	}
	s.RegisterShare(share.ID)
	committed := false
	defer func() {
		if !committed {
			_ = s.store.DeleteShare(share.ID)
			s.RemoveShare(share.ID)
		}
	}()
	invitationID := randomToken(16)
	connection, usedAddress, err := s.dialPaired(ctx, device, address)
	if err != nil {
		return model.Share{}, err
	}
	defer connection.Close()
	stopConn := s.bindControlConn(ctx, connection, 15*time.Second)
	defer stopConn()
	framer := protocol.NewFramer(connection)
	config := s.store.Config()
	hello := protocol.Hello{Type: "hello", Protocol: model.ProtocolVersion, Operation: "share_invite", DeviceID: config.DeviceID, DeviceName: config.DeviceName, ListenPort: s.listenPort}
	if err := framer.WriteJSON(hello); err != nil {
		return model.Share{}, err
	}
	if err := framer.WriteJSON(protocol.ShareInvite{Type: "share_invite", ID: invitationID, ShareID: share.ID, Name: share.Name}); err != nil {
		return model.Share{}, err
	}
	var result protocol.Result
	if err := framer.ReadJSON(&result); err != nil {
		return model.Share{}, err
	}
	if !result.OK {
		return model.Share{}, errors.New(result.Message)
	}
	if usedAddress != "" && usedAddress != share.PeerAddress {
		share.PeerAddress = usedAddress
		_ = s.saveTransferAwareShare(share, true)
	}
	s.touchPairedDevice(device.ID, "", usedAddress)
	committed = true
	s.log("info", share.ID, "已向 “"+device.Name+"” 发送文件夹同步邀请")
	return share, nil
}

func (s *Service) AcceptShareInvitation(ctx context.Context, invitationID, path string, auto bool, interval int) (model.Share, error) {
	s.peerControlMu.RLock()
	defer s.peerControlMu.RUnlock()
	s.mu.RLock()
	invitation, exists := s.shareInvitations[invitationID]
	s.mu.RUnlock()
	if !exists {
		return model.Share{}, errors.New("同步邀请不存在")
	}
	if invitation.Role != "" {
		return s.acceptGroup(ctx, invitation, path, auto, interval)
	}
	device, paired := s.store.PairedDevice(invitation.DeviceID)
	if !paired {
		return model.Share{}, errors.New("邀请设备不再处于配对状态")
	}
	address := invitation.Address
	if address == "" {
		address = s.bestDeviceAddress(device)
	}
	share := model.Share{ID: invitation.ShareID, Name: invitation.Name, Path: path, PeerDeviceID: invitation.DeviceID, PeerAddress: address, State: "active", AutoSync: auto, IntervalSeconds: interval}
	if err := s.saveTransferAwareShare(share, false); err != nil {
		return model.Share{}, err
	}
	s.RegisterShare(share.ID)
	committed := false
	defer func() {
		if !committed {
			_ = s.store.DeleteShare(share.ID)
			s.RemoveShare(share.ID)
		}
	}()
	connection, usedAddress, err := s.dialPaired(ctx, device, address)
	if err != nil {
		return model.Share{}, err
	}
	defer connection.Close()
	stopConn := s.bindControlConn(ctx, connection, 15*time.Second)
	defer stopConn()
	framer := protocol.NewFramer(connection)
	config := s.store.Config()
	hello := protocol.Hello{Type: "hello", Protocol: model.ProtocolVersion, Operation: "share_accept", DeviceID: config.DeviceID, DeviceName: config.DeviceName, ListenPort: s.listenPort}
	if err := framer.WriteJSON(hello); err != nil {
		return model.Share{}, err
	}
	if err := framer.WriteJSON(protocol.ShareAccept{Type: "share_accept", ID: invitation.ID, ShareID: invitation.ShareID}); err != nil {
		return model.Share{}, err
	}
	var result protocol.Result
	if err := framer.ReadJSON(&result); err != nil {
		return model.Share{}, err
	}
	if !result.OK {
		return model.Share{}, errors.New(result.Message)
	}
	if usedAddress != "" && usedAddress != share.PeerAddress {
		share.PeerAddress = usedAddress
		_ = s.saveTransferAwareShare(share, true)
	}
	s.touchPairedDevice(device.ID, "", usedAddress)
	committed = true
	s.mu.Lock()
	delete(s.shareInvitations, invitationID)
	s.mu.Unlock()
	_ = s.store.RemoveShareInvitation(invitationID)
	s.log("success", share.ID, "已接受来自 “"+device.Name+"” 的同步邀请")
	go func() { _ = s.SyncShare(s.ctx, share.ID, true) }()
	return share, nil
}

func (s *Service) handleShareInvite(connection *tls.Conn, framer *protocol.Framer, hello protocol.Hello) {
	device, err := s.requirePaired(connection, hello.DeviceID)
	if err != nil {
		_ = writeError(framer, "unpaired", err.Error())
		return
	}
	var request protocol.ShareInvite
	if err := framer.ReadJSON(&request); err != nil {
		return
	}
	if request.Type != "share_invite" || !safeProtocolID(request.ID) || !safeProtocolID(request.ShareID) || strings.TrimSpace(request.Name) == "" {
		_ = writeError(framer, "invite", "无效的文件夹同步邀请")
		return
	}
	if _, exists := s.store.Share(request.ShareID); exists {
		_ = writeError(framer, "invite", "同步空间已经存在")
		return
	}
	address := remoteAddress(connection.RemoteAddr(), hello.ListenPort)
	s.touchPairedDevice(device.ID, hello.DeviceName, address)
	invitation := model.ShareInvitation{ID: request.ID, ShareID: request.ShareID, Name: request.Name, DeviceID: hello.DeviceID, DeviceName: device.Name, Address: address, CreatedAt: time.Now()}
	if err := s.store.SaveShareInvitation(invitation); err != nil {
		_ = writeError(framer, "invite", err.Error())
		return
	}
	s.mu.Lock()
	s.shareInvitations[request.ID] = invitation
	s.mu.Unlock()
	s.log("info", "", "收到来自 “"+device.Name+"” 的文件夹同步邀请")
	_ = framer.WriteJSON(protocol.Result{Type: "result", OK: true})
}

func (s *Service) handleShareAccept(connection *tls.Conn, framer *protocol.Framer, hello protocol.Hello) {
	device, err := s.requirePaired(connection, hello.DeviceID)
	if err != nil {
		_ = writeError(framer, "unpaired", err.Error())
		return
	}
	var request protocol.ShareAccept
	if err := framer.ReadJSON(&request); err != nil {
		return
	}
	share, exists := s.store.Share(request.ShareID)
	if share.LocalRole != "" {
		_, err = s.editGroup(share.ID, func(sh *model.Share, exists bool) error {
			if exists {
				for i, m := range sh.Members {
					if m.Legacy && m.DeviceID == hello.DeviceID && m.InvitationID == request.ID {
						sh.Members[i].State = "active"
						if address := remoteAddress(connection.RemoteAddr(), hello.ListenPort); address != "" {
							sh.Members[i].Address = address
						}
						sh.RefreshMembers()
						return nil
					}
				}
			}
			return errors.New("无此设备的旧版邀请")
		})
		if err != nil {
			_ = writeError(framer, "share", err.Error())
			return
		}
		_ = framer.WriteJSON(protocol.Result{Type: "result", OK: true})
		return
	}
	if !exists || share.PeerDeviceID != hello.DeviceID || share.State != "pending" {
		_ = writeError(framer, "share", "没有对应的待处理同步空间")
		return
	}
	share.State = "active"
	share.PeerAddress = remoteAddress(connection.RemoteAddr(), hello.ListenPort)
	if err := s.saveTransferAwareShare(share, true); err != nil {
		_ = writeError(framer, "share", err.Error())
		return
	}
	s.touchPairedDevice(device.ID, hello.DeviceName, share.PeerAddress)
	_ = framer.WriteJSON(protocol.Result{Type: "result", OK: true})
	s.log("success", share.ID, "“"+device.Name+"” 已接受文件夹同步邀请")
}

func (s *Service) requirePaired(connection *tls.Conn, deviceID string) (model.PairedDevice, error) {
	device, paired := s.store.PairedDevice(deviceID)
	if !paired {
		return model.PairedDevice{}, errors.New("设备尚未配对")
	}
	peerKey, err := peerIdentity(connection)
	if err != nil || peerKey != device.PublicKey {
		return model.PairedDevice{}, errors.New("设备身份不匹配")
	}
	return device, nil
}

func (s *Service) bestDeviceAddress(device model.PairedDevice) string {
	addrs := s.deviceAddresses(device)
	if len(addrs) == 0 {
		return ""
	}
	return addrs[0]
}

func (s *Service) deviceAddresses(device model.PairedDevice, preferred ...string) []string {
	var result []string
	appendAddr := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr != "" && !slices.Contains(result, addr) {
			result = append(result, addr)
		}
	}
	for _, addr := range preferred {
		appendAddr(addr)
	}
	if s.discovery != nil {
		if nearby, exists := s.discovery.Device(device.ID); exists && nearby.Online {
			for _, addr := range nearby.Addresses {
				appendAddr(addr)
			}
		}
	}
	for _, addr := range device.Addresses {
		appendAddr(addr)
	}
	return result
}

func (s *Service) dialPaired(ctx context.Context, device model.PairedDevice, preferred ...string) (*tls.Conn, string, error) {
	addrs := s.deviceAddresses(device, preferred...)
	if len(addrs) == 0 {
		return nil, "", errors.New("设备尚未提供连接地址")
	}
	var lastErr error
	for _, addr := range addrs {
		conn, err := s.dialTLS(ctx, addr, &device)
		if err == nil {
			return conn, addr, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
	}
	return nil, "", lastErr
}

func prependAddress(existing []string, address string) []string {
	address = strings.TrimSpace(address)
	if address == "" {
		return existing
	}
	result := make([]string, 0, min(len(existing)+1, 8))
	result = append(result, address)
	for _, item := range existing {
		item = strings.TrimSpace(item)
		if item != "" && !slices.Contains(result, item) && len(result) < 8 {
			result = append(result, item)
		}
	}
	return result
}

// touchPairedDevice records live reachability after an authenticated handshake.
// Callers must already hold peerControlMu.RLock or an active sync/transfer slot.
func (s *Service) touchPairedDevice(deviceID, name, address string) {
	_ = s.store.TouchPairedDevice(deviceID, name, func(existing []string) []string {
		return prependAddress(existing, address)
	}, 10*time.Second)
}
