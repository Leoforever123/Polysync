package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"polysync/internal/model"
	"polysync/internal/rootidentity"
)

type cachedConflict struct {
	size     int64
	modTime  int64
	seenGen  uint64
	conflict model.Conflict
}

var storeBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 256*1024)
		return &buf
	},
}

type Store struct {
	dir               string
	configPath        string
	mu                sync.RWMutex
	config            model.Config
	lastPersistedSeen map[string]time.Time
	conflictMu        sync.Mutex
	conflictGen       uint64
	conflictCache     map[string]cachedConflict
	conflictByID      map[string]string
	baselineMu        sync.Mutex
	baselineDigests   map[string][sha256.Size]byte
}

func Open(dir, listenAddr, uiAddr string) (*Store, error) {
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("find config directory: %w", err)
		}
		dir = filepath.Join(base, "Polysync")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}

	s := &Store{
		dir:               dir,
		configPath:        filepath.Join(dir, "config.json"),
		lastPersistedSeen: make(map[string]time.Time),
		conflictCache:     make(map[string]cachedConflict),
		conflictByID:      make(map[string]string),
		baselineDigests:   make(map[string][sha256.Size]byte),
	}
	data, err := os.ReadFile(s.configPath)
	if err == nil {
		if err := json.Unmarshal(data, &s.config); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config: %w", err)
	} else {
		host, _ := os.Hostname()
		s.config = model.Config{
			DeviceID:   randomHex(16),
			DeviceName: host,
			ListenAddr: listenAddr,
			UIAddr:     uiAddr,
			CreatedAt:  time.Now(),
		}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	}

	if listenAddr != "" {
		s.config.ListenAddr = listenAddr
	}
	if uiAddr != "" {
		s.config.UIAddr = uiAddr
	}
	if s.config.DeviceID == "" {
		s.config.DeviceID = randomHex(16)
	}
	if s.config.DeviceName == "" {
		s.config.DeviceName = runtime.GOOS + "-device"
	}
	if err := s.ensureIdentityLocked(); err != nil {
		return nil, err
	}
	for i := range s.config.Shares {
		if s.config.Shares[i].State == "" {
			s.config.Shares[i].State = "legacy"
		}
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) Config() model.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.config)
}

func (s *Store) Share(id string) (model.Share, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, share := range s.config.Shares {
		if share.ID == id {
			share.Members = append([]model.ShareMember(nil), share.Members...)
			return share, true
		}
	}
	return model.Share{}, false
}

func (s *Store) AddShare(share model.Share) error {
	if _, exists := s.Share(share.ID); exists {
		return fmt.Errorf("share %q already exists", share.ID)
	}
	if share.Path != "" {
		id, err := rootidentity.Bind(share.Path)
		if err != nil {
			return fmt.Errorf("无法标记同步文件夹：%w", err)
		}
		share.RootID = id
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.config.Shares {
		if existing.ID == share.ID {
			return fmt.Errorf("share %q already exists", share.ID)
		}
	}
	s.config.Shares = append(s.config.Shares, share)
	if err := s.saveLocked(); err != nil {
		s.config.Shares = s.config.Shares[:len(s.config.Shares)-1]
		return err
	}
	return nil
}

func (s *Store) UpdateShare(share model.Share) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.Shares {
		if s.config.Shares[i].ID == share.ID {
			old := s.config.Shares[i]
			// Ordinary settings and membership changes never adopt another disk.
			share.RootID = old.RootID
			share.RetryOnReturn = old.RetryOnReturn
			s.config.Shares[i] = share
			if err := s.saveLocked(); err != nil {
				s.config.Shares[i] = old
				return err
			}
			return nil
		}
	}
	return fmt.Errorf("share %q not found", share.ID)
}

// SetVolumeRetry persists a user's interrupted sync across an application restart.
func (s *Store) SetVolumeRetry(id string, retry bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.Shares {
		sh := &s.config.Shares[i]
		if sh.ID != id {
			continue
		}
		if sh.RetryOnReturn == retry {
			return nil
		}
		sh.RetryOnReturn = retry
		if err := s.saveLocked(); err != nil {
			sh.RetryOnReturn = !retry
			return err
		}
		return nil
	}
	return errors.New("同步文件夹已变更")
}

// BindMigratedRoot only fills the missing identity of the configuration we verified.
func (s *Store) BindMigratedRoot(id, path, rootID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.Shares {
		sh := &s.config.Shares[i]
		if sh.ID != id || sh.Path != path {
			continue
		}
		if sh.RootID == rootID {
			return nil
		}
		if sh.RootID != "" {
			return errors.New("文件夹身份已更新")
		}
		sh.RootID = rootID
		if err := s.saveLocked(); err != nil {
			sh.RootID = ""
			return err
		}
		return nil
	}
	return errors.New("同步文件夹已变更")
}

// SetPeerAddress updates only the authenticated legacy connection, preserving
// settings and other members that may have changed since the handshake.
func (s *Store) SetPeerAddress(id, deviceID, address string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, share := range s.config.Shares {
		if share.ID != id {
			continue
		}
		if share.LocalRole != "" {
			member := slices.IndexFunc(share.Members, func(m model.ShareMember) bool {
				return m.DeviceID == deviceID && m.Legacy && m.State == "active"
			})
			if member < 0 {
				return errors.New("该旧版连接已断开")
			}
			share.Members = slices.Clone(share.Members)
			share.Members[member].Address = address
			share.RefreshMembers()
		} else {
			if share.PeerDeviceID != deviceID {
				return errors.New("设备不属于此同步文件夹")
			}
			share.PeerAddress = address
		}
		previous := s.config.Shares[i]
		s.config.Shares[i] = share
		if err := s.saveLocked(); err != nil {
			s.config.Shares[i] = previous
			return err
		}
		return nil
	}
	return fmt.Errorf("share %q not found", id)
}

func (s *Store) DeleteShare(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.Shares {
		if s.config.Shares[i].ID == id {
			previous := cloneConfig(s.config)
			s.config.Shares = append(s.config.Shares[:i], s.config.Shares[i+1:]...)
			if err := s.saveLocked(); err != nil {
				s.config = previous
				return err
			}
			return nil
		}
	}
	return fmt.Errorf("share %q not found", id)
}

func (s *Store) SetDeviceName(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("设备名称不能为空")
	}
	s.config.DeviceName = name
	return s.saveLocked()
}

func (s *Store) Identity() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	publicKey, err := base64.RawStdEncoding.DecodeString(s.config.IdentityPublicKey)
	if err != nil || len(publicKey) != ed25519.PublicKeySize {
		return nil, nil, errors.New("invalid device public key")
	}
	privateKey, err := base64.RawStdEncoding.DecodeString(s.config.IdentityPrivateKey)
	if err != nil || len(privateKey) != ed25519.PrivateKeySize {
		return nil, nil, errors.New("invalid device private key")
	}
	return ed25519.PublicKey(publicKey), ed25519.PrivateKey(privateKey), nil
}

func (s *Store) PairedDevice(id string) (model.PairedDevice, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, device := range s.config.PairedDevices {
		if device.ID == id {
			return device, true
		}
	}
	return model.PairedDevice{}, false
}

func (s *Store) SavePairedDevice(device model.PairedDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastPersistedSeen, device.ID)
	for i := range s.config.PairedDevices {
		if s.config.PairedDevices[i].ID == device.ID {
			if device.PairedAt.IsZero() {
				device.PairedAt = s.config.PairedDevices[i].PairedAt
			}
			s.config.PairedDevices[i] = device
			return s.saveLocked()
		}
	}
	if device.PairedAt.IsZero() {
		device.PairedAt = time.Now()
	}
	s.config.PairedDevices = append(s.config.PairedDevices, device)
	return s.saveLocked()
}

// TouchPairedDevice updates in-memory LastSeen/Name/Addresses immediately and
// persists config.json when metadata changes or persisted LastSeen is stale.
func (s *Store) TouchPairedDevice(id, name string, updateAddresses func([]string) []string, persistEvery time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.PairedDevices {
		dev := &s.config.PairedDevices[i]
		if dev.ID != id {
			continue
		}
		changed := false
		if trimmed := strings.TrimSpace(name); trimmed != "" && dev.Name != trimmed {
			dev.Name = trimmed
			changed = true
		}
		if updateAddresses != nil {
			nextAddrs := updateAddresses(dev.Addresses)
			if !slices.Equal(dev.Addresses, nextAddrs) {
				dev.Addresses = nextAddrs
				changed = true
			}
		}
		now := time.Now()
		prevSeen := dev.LastSeen
		dev.LastSeen = now
		lastSaved := s.lastPersistedSeen[id]
		if changed || prevSeen.IsZero() || now.Sub(prevSeen) >= persistEvery || lastSaved.IsZero() || now.Sub(lastSaved) >= persistEvery {
			if err := s.saveLocked(); err != nil {
				return err
			}
			if s.lastPersistedSeen == nil {
				s.lastPersistedSeen = make(map[string]time.Time)
			}
			s.lastPersistedSeen[id] = now
		}
		return nil
	}
	return nil
}

func (s *Store) RemovePairedDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.config.PairedDevices {
		if s.config.PairedDevices[i].ID == id {
			// Retain local workspace access (especially Android export), but never
			// resume its old relationship merely because the device pairs again.
			previous := cloneConfig(s.config)
			delete(s.lastPersistedSeen, id)
			s.config.PairedDevices = append(s.config.PairedDevices[:i], s.config.PairedDevices[i+1:]...)
			for j := range s.config.Shares {
				if s.config.Shares[j].LocalRole != "" {
					space := &s.config.Shares[j]
					kept := space.Members[:0]
					for _, m := range space.Members {
						if m.DeviceID != id {
							kept = append(kept, m)
						}
					}
					if len(kept) == len(space.Members) {
						continue
					}
					space.Members = kept
					if len(kept) == 0 {
						space.State = "unpaired"
						space.AutoSync = false
					} else {
						space.RefreshMembers()
					}
				} else if s.config.Shares[j].PeerDeviceID == id {
					s.config.Shares[j].State = "unpaired"
					s.config.Shares[j].AutoSync = false
				}
			}
			kept := s.config.ShareInvitations[:0]
			for _, invitation := range s.config.ShareInvitations {
				if invitation.DeviceID != id {
					kept = append(kept, invitation)
				}
			}
			s.config.ShareInvitations = kept
			if err := s.saveLocked(); err != nil {
				s.config = previous
				return err
			}
			return nil
		}
	}
	return fmt.Errorf("paired device %q not found", id)
}

func (s *Store) SaveShareInvitation(invitation model.ShareInvitation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneConfig(s.config)
	for i := range s.config.ShareInvitations {
		if s.config.ShareInvitations[i].ID == invitation.ID {
			s.config.ShareInvitations[i] = invitation
			return s.saveConfigOrRestoreLocked(previous)
		}
	}
	s.config.ShareInvitations = append(s.config.ShareInvitations, invitation)
	return s.saveConfigOrRestoreLocked(previous)
}

func (s *Store) RemoveShareInvitation(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneConfig(s.config)
	for i := range s.config.ShareInvitations {
		if s.config.ShareInvitations[i].ID == id {
			s.config.ShareInvitations = append(s.config.ShareInvitations[:i], s.config.ShareInvitations[i+1:]...)
			return s.saveConfigOrRestoreLocked(previous)
		}
	}
	return nil
}

func (s *Store) SaveConflict(conflict model.Conflict) error {
	dir := filepath.Join(s.dir, "conflicts", safeName(conflict.ShareID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(conflict)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, safeName(conflict.ID)+".json")
	if err := atomicWrite(path, data, 0o600); err != nil {
		return err
	}
	if info, statErr := os.Stat(path); statErr == nil {
		s.conflictMu.Lock()
		if s.conflictCache == nil {
			s.conflictCache = make(map[string]cachedConflict)
		}
		if s.conflictByID == nil {
			s.conflictByID = make(map[string]string)
		}
		s.conflictCache[path] = cachedConflict{size: info.Size(), modTime: info.ModTime().UnixNano(), seenGen: s.conflictGen, conflict: conflict}
		s.conflictByID[conflict.ID] = path
		s.conflictMu.Unlock()
	}
	return nil
}

func (s *Store) Conflicts() ([]model.Conflict, error) {
	return s.loadConflicts(filepath.Join(s.dir, "conflicts"), true)
}

func (s *Store) ShareConflicts(shareID string) ([]model.Conflict, error) {
	return s.loadConflicts(filepath.Join(s.dir, "conflicts", safeName(shareID)), false)
}

func (s *Store) loadConflicts(root string, fullScan bool) ([]model.Conflict, error) {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		if fullScan {
			s.conflictMu.Lock()
			clear(s.conflictCache)
			clear(s.conflictByID)
			s.conflictMu.Unlock()
		}
		return nil, nil
	}
	var gen uint64
	if fullScan {
		s.conflictMu.Lock()
		s.conflictGen++
		gen = s.conflictGen
		s.conflictMu.Unlock()
	}
	var result []model.Conflict
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".json" {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr == nil {
			s.conflictMu.Lock()
			cached, ok := s.conflictCache[path]
			if ok && cached.size == info.Size() && cached.modTime == info.ModTime().UnixNano() {
				if fullScan {
					cached.seenGen = gen
					s.conflictCache[path] = cached
				}
				if s.conflictByID == nil {
					s.conflictByID = make(map[string]string)
				}
				s.conflictByID[cached.conflict.ID] = path
				s.conflictMu.Unlock()
				result = append(result, cached.conflict)
				return nil
			}
			s.conflictMu.Unlock()
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var conflict model.Conflict
		if err := json.Unmarshal(data, &conflict); err != nil {
			s.conflictMu.Lock()
			if old, existed := s.conflictCache[path]; existed {
				if s.conflictByID[old.conflict.ID] == path {
					delete(s.conflictByID, old.conflict.ID)
				}
				delete(s.conflictCache, path)
			}
			s.conflictMu.Unlock()
			return err
		}
		if infoErr == nil {
			s.conflictMu.Lock()
			if s.conflictCache == nil {
				s.conflictCache = make(map[string]cachedConflict)
			}
			if s.conflictByID == nil {
				s.conflictByID = make(map[string]string)
			}
			s.conflictCache[path] = cachedConflict{size: info.Size(), modTime: info.ModTime().UnixNano(), seenGen: gen, conflict: conflict}
			s.conflictByID[conflict.ID] = path
			s.conflictMu.Unlock()
		}
		result = append(result, conflict)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil && fullScan {
		s.conflictMu.Lock()
		for path, cached := range s.conflictCache {
			if cached.seenGen != gen {
				if s.conflictByID[cached.conflict.ID] == path {
					delete(s.conflictByID, cached.conflict.ID)
				}
				delete(s.conflictCache, path)
			}
		}
		s.conflictMu.Unlock()
	}
	return result, err
}

func (s *Store) Conflict(id string) (model.Conflict, bool, error) {
	if id != "" {
		s.conflictMu.Lock()
		path := s.conflictByID[id]
		cached, hasCached := s.conflictCache[path]
		s.conflictMu.Unlock()
		if path != "" {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if hasCached && cached.size == info.Size() && cached.modTime == info.ModTime().UnixNano() && cached.conflict.ID == id {
					return cached.conflict, true, nil
				}
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					return model.Conflict{}, false, readErr
				}
				var conflict model.Conflict
				if unmarshalErr := json.Unmarshal(data, &conflict); unmarshalErr != nil {
					s.conflictMu.Lock()
					delete(s.conflictCache, path)
					if s.conflictByID[id] == path {
						delete(s.conflictByID, id)
					}
					s.conflictMu.Unlock()
					return model.Conflict{}, false, unmarshalErr
				}
				s.conflictMu.Lock()
				if s.conflictCache == nil {
					s.conflictCache = make(map[string]cachedConflict)
				}
				if s.conflictByID == nil {
					s.conflictByID = make(map[string]string)
				}
				s.conflictCache[path] = cachedConflict{size: info.Size(), modTime: info.ModTime().UnixNano(), seenGen: s.conflictGen, conflict: conflict}
				s.conflictByID[conflict.ID] = path
				s.conflictMu.Unlock()
				if conflict.ID == id {
					return conflict, true, nil
				}
			} else if errors.Is(err, os.ErrNotExist) {
				s.conflictMu.Lock()
				delete(s.conflictCache, path)
				if s.conflictByID[id] == path {
					delete(s.conflictByID, id)
				}
				s.conflictMu.Unlock()
			}
		}
	}
	conflicts, err := s.Conflicts()
	if err != nil {
		return model.Conflict{}, false, err
	}
	for _, conflict := range conflicts {
		if conflict.ID == id {
			return conflict, true, nil
		}
	}
	return model.Conflict{}, false, nil
}

func (s *Store) PutObject(root *os.Root, entry model.Entry) error {
	if !validObjectHash(entry.Hash) {
		return errors.New("invalid object hash")
	}
	destination := s.ObjectPath(entry.Hash)
	if _, err := os.Stat(destination); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	input, err := root.Open(filepath.FromSlash(entry.Path))
	if err != nil {
		return err
	}
	defer input.Close()
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".object-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	bufPtr := storeBufferPool.Get().(*[]byte)
	defer storeBufferPool.Put(bufPtr)
	hash := sha256.New()
	if _, err := io.CopyBuffer(io.MultiWriter(tmp, hash), input, *bufPtr); err != nil {
		tmp.Close()
		return err
	}
	var sum [sha256.Size]byte
	if hex.EncodeToString(hash.Sum(sum[:0])) != entry.Hash {
		tmp.Close()
		return errors.New("file changed while caching object")
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destination); err != nil && !errors.Is(err, os.ErrExist) {
		if _, statErr := os.Stat(destination); statErr != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ObjectPath(hash string) string {
	if !validObjectHash(hash) {
		return filepath.Join(s.dir, "objects", "invalid")
	}
	return filepath.Join(s.dir, "objects", hash[:2], hash[2:])
}

func validObjectHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func baselineEntriesDigest(entries []model.Entry) [sha256.Size]byte {
	h := sha256.New()
	var num [20]byte
	binary.LittleEndian.PutUint64(num[:8], uint64(len(entries)))
	_, _ = h.Write(num[:8])
	for _, e := range entries {
		binary.LittleEndian.PutUint64(num[:8], uint64(len(e.Path)))
		binary.LittleEndian.PutUint64(num[8:16], uint64(len(e.Hash)))
		_, _ = h.Write(num[:16])
		_, _ = io.WriteString(h, e.Path)
		_, _ = io.WriteString(h, e.Hash)
		binary.LittleEndian.PutUint64(num[:8], uint64(e.Size))
		binary.LittleEndian.PutUint64(num[8:16], uint64(e.ModTime))
		binary.LittleEndian.PutUint32(num[16:20], e.Mode)
		_, _ = h.Write(num[:20])
	}
	var out [sha256.Size]byte
	h.Sum(out[:0])
	return out
}

func (s *Store) LoadBaseline(shareID, peerID string) ([]model.Entry, error) {
	path := s.baselinePath(shareID, peerID)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var baseline model.Baseline
	if err := json.Unmarshal(data, &baseline); err != nil {
		return nil, err
	}
	key := shareID + "\x00" + peerID
	digest := baselineEntriesDigest(baseline.Entries)
	s.baselineMu.Lock()
	if s.baselineDigests == nil {
		s.baselineDigests = make(map[string][sha256.Size]byte)
	}
	s.baselineDigests[key] = digest
	s.baselineMu.Unlock()
	return baseline.Entries, nil
}

func (s *Store) SaveBaseline(shareID, peerID string, entries []model.Entry) error {
	path := s.baselinePath(shareID, peerID)
	key := shareID + "\x00" + peerID
	digest := baselineEntriesDigest(entries)
	s.baselineMu.Lock()
	prev, hadPrev := s.baselineDigests[key]
	s.baselineMu.Unlock()
	if hadPrev && prev == digest {
		now := time.Now()
		if err := os.Chtimes(path, now, now); err == nil {
			return nil
		}
	}
	dir := filepath.Join(s.dir, "state", safeName(shareID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	baseline := model.Baseline{PeerID: peerID, Entries: entries, SavedAt: time.Now()}
	data, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	if err := atomicWrite(path, data, 0o600); err != nil {
		return err
	}
	s.baselineMu.Lock()
	if s.baselineDigests == nil {
		s.baselineDigests = make(map[string][sha256.Size]byte)
	}
	s.baselineDigests[key] = digest
	s.baselineMu.Unlock()
	return nil
}

func (s *Store) baselinePath(shareID, peerID string) string {
	return filepath.Join(s.dir, "state", safeName(shareID), safeName(peerID)+".json")
}

func (s *Store) saveConfigOrRestoreLocked(previous model.Config) error {
	if err := s.saveLocked(); err != nil {
		s.config = previous
		return err
	}
	return nil
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.config, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.configPath, data, 0o600)
}

func (s *Store) ensureIdentityLocked() error {
	if s.config.IdentityPublicKey != "" && s.config.IdentityPrivateKey != "" {
		return nil
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	s.config.IdentityPublicKey = base64.RawStdEncoding.EncodeToString(publicKey)
	s.config.IdentityPrivateKey = base64.RawStdEncoding.EncodeToString(privateKey)
	return nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randomHex(bytes int) string {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func RandomID() string     { return randomHex(12) }
func RandomSecret() string { return randomHex(32) }

func safeName(value string) string {
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func cloneConfig(config model.Config) model.Config {
	copyConfig := config
	copyConfig.Shares = append([]model.Share(nil), config.Shares...)
	for i := range copyConfig.Shares {
		copyConfig.Shares[i].Members = append([]model.ShareMember(nil), copyConfig.Shares[i].Members...)
	}
	copyConfig.PairedDevices = append([]model.PairedDevice(nil), config.PairedDevices...)
	copyConfig.ShareInvitations = append([]model.ShareInvitation(nil), config.ShareInvitations...)
	for i := range copyConfig.PairedDevices {
		copyConfig.PairedDevices[i].Addresses = append([]string(nil), copyConfig.PairedDevices[i].Addresses...)
	}
	return copyConfig
}

// LastSyncTime uses the successful baseline's write time without loading a
// potentially large file manifest on the native menu thread.
func (s *Store) LastSyncTime(shareID, peerID string) time.Time {
	info, err := os.Stat(s.baselinePath(shareID, peerID))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}
