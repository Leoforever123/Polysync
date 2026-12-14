package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"polysync/internal/model"
	"polysync/internal/syncer"
)

func revisionManifest(entries []model.Entry) map[string]model.Entry {
	files := make(map[string]model.Entry, len(entries))
	for _, e := range entries {
		files[e.Path] = e
	}
	return files
}

func observeGroup(state *model.GroupState, files map[string]model.Entry, device string, writable bool) error {
	_, err := observeGroupChanged(state, files, device, writable)
	return err
}

func observeGroupChanged(state *model.GroupState, files map[string]model.Entry, device string, writable bool) (bool, error) {
	changed := len(state.Pending) > 0
	// Pending contains the intended state before a previous interrupted commit.
	// Only absorb versions whose content actually reached the working tree.
	for name, rev := range state.Pending {
		if files[name].Hash == rev.Hash {
			state.Records[name] = rev
		}
	}
	state.Pending = nil
	for n, e := range files {
		if old, ok := state.Records[n]; ok && e.Hash == old.Hash && e.Size != old.Size {
			old.Size = e.Size
			state.Records[n] = old
			changed = true
		}
	}
	if !writable {
		return changed, nil
	}
	update := func(name string, e model.Entry) error {
		old := state.Records[name]
		if e.Hash == old.Hash {
			return nil
		}
		clock := maps.Clone(old.Clock)
		if clock == nil {
			clock = make(map[string]uint64)
		}
		if clock[device] == ^uint64(0) {
			return errors.New("文件版本计数已耗尽")
		}
		clock[device]++
		e.Path = name
		next := model.GroupRevision{Entry: e, Clock: clock, ConflictOrigin: old.ConflictOrigin, Forks: old.Forks}
		if old.Hash != "" && len(old.Clock) > 0 {
			next.Parent = &model.GroupAncestor{Hash: old.Hash, Clock: old.Clock}
		}
		state.Records[name] = next
		changed = true
		return nil
	}
	for name, e := range files {
		if err := update(name, e); err != nil {
			return false, err
		}
	}
	for name, rev := range state.Records {
		if _, ok := files[name]; !ok && rev.Hash != "" {
			if err := update(name, model.Entry{}); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}

func groupAncestorEqual(a, b *model.GroupAncestor) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Hash == b.Hash && maps.Equal(a.Clock, b.Clock)
}

func groupRevisionEqual(a, b model.GroupRevision) bool {
	if a.Entry != b.Entry || a.ConflictOrigin != b.ConflictOrigin || !maps.Equal(a.Clock, b.Clock) || !groupAncestorEqual(a.Parent, b.Parent) || len(a.Forks) != len(b.Forks) {
		return false
	}
	for id, fa := range a.Forks {
		fb, ok := b.Forks[id]
		if !ok || fa[0].Hash != fb[0].Hash || fa[1].Hash != fb[1].Hash || !maps.Equal(fa[0].Clock, fb[0].Clock) || !maps.Equal(fa[1].Clock, fb[1].Clock) {
			return false
		}
	}
	return true
}

func revisionsEqual(a, b model.Revisions) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !groupRevisionEqual(va, vb) {
			return false
		}
	}
	return true
}

func dominates(a, b map[string]uint64) bool {
	for id, n := range b {
		if a[id] < n {
			return false
		}
	}
	return true
}

func validateGroupOffer(shareID string, records model.Revisions, readOnly bool) error {
	if readOnly && len(records) > 0 {
		return errors.New("此跟随设备仅有接收权限")
	}
	for name, rev := range records {
		if err := syncer.ValidateRelativePath(name); err != nil {
			return err
		}
		if (rev.ConflictOrigin != "" && !validHex(rev.ConflictOrigin, sha256.Size)) || name != rev.Path || rev.Size < 0 || rev.Size > 16<<30 || len(rev.Clock) == 0 || len(rev.Clock) > 1024 {
			return errors.New("无效的文件版本记录")
		}
		if err := validateForks(shareID, name, rev); err != nil {
			return err
		}
		if !validClock(rev.Clock) {
			return errors.New("无效的设备版本")
		}
		if p := rev.Parent; p != nil {
			if !validClock(p.Clock) || !validHex(p.Hash, sha256.Size) || !dominates(rev.Clock, p.Clock) || dominates(p.Clock, rev.Clock) {
				return errors.New("无效的共同版本记录")
			}
		}
		if rev.Hash != "" && !validHex(rev.Hash, sha256.Size) {
			return errors.New("无效的内容摘要")
		}
	}
	return nil
}

func validHex(hash string, size int) bool {
	if len(hash) != size*2 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validClock(clock map[string]uint64) bool {
	if len(clock) == 0 || len(clock) > 1024 {
		return false
	}
	for id, n := range clock {
		if id == "" || len(id) > 128 || n == 0 {
			return false
		}
	}
	return true
}

// The same logical fork has the same identity whichever neighbor saw it first.
// Individual branches matter: a later recurrence can have identical file bytes.
func forkID(name string, fork model.GroupFork) (string, error) {
	a, b := fork[0], fork[1]
	h := sha256.New()
	if err := json.NewEncoder(h).Encode([]any{name, a.Hash, a.Clock, b.Hash, b.Clock}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func conflictID(shareID, event string) string {
	h := sha256.Sum256([]byte(shareID + "\x00" + event))
	return hex.EncodeToString(h[:16])
}

func validateForks(shareID, name string, rev model.GroupRevision) error {
	// An immutable pair of branch versions can only describe one conflict.
	slots := make(map[string]bool, len(rev.Forks))
	for id, fork := range rev.Forks {
		a, b := fork[0], fork[1]
		if a.Hash >= b.Hash || (a.Hash != "" && !validHex(a.Hash, sha256.Size)) || !validHex(b.Hash, sha256.Size) ||
			!validClock(a.Clock) || !validClock(b.Clock) || dominates(a.Clock, b.Clock) || dominates(b.Clock, a.Clock) ||
			!dominates(rev.Clock, a.Clock) || !dominates(rev.Clock, b.Clock) {
			return errors.New("分叉与该文件的版本不一致")
		}
		merged := joinClock(a.Clock, b.Clock)
		if maps.Equal(merged, rev.Clock) && rev.Hash != b.Hash {
			return errors.New("分叉与已提交的文件内容不一致")
		}
		expected, err := forkID(name, fork)
		if err != nil || id != conflictID(shareID, expected) {
			return errors.New("文件分叉摘要无效")
		}
		left, err := json.Marshal(a.Clock)
		if err != nil {
			return err
		}
		right, err := json.Marshal(b.Clock)
		if err != nil {
			return err
		}
		x, y := string(left), string(right)
		slot := min(x, y) + "|" + max(x, y)
		if slots[slot] {
			return errors.New("同一分叉版本出现了不同内容")
		}
		slots[slot] = true
	}
	return nil
}

// Keep witnesses already sealed into our copy. An offer can introduce a
// witness only as part of causal history we have not previously accepted.
func inheritForks(local, remote model.GroupRevision) map[string]model.GroupFork {
	forks := maps.Clone(local.Forks)
	for id, fork := range remote.Forks {
		if contradictsBranch(local, fork[0]) || contradictsBranch(local, fork[1]) {
			continue
		}
		if dominates(local.Clock, fork[0].Clock) && dominates(local.Clock, fork[1].Clock) {
			continue
		}
		if forks == nil {
			forks = make(map[string]model.GroupFork)
		}
		forks[id] = fork
	}
	return forks
}

func contradictsBranch(local model.GroupRevision, branch model.GroupAncestor) bool {
	if maps.Equal(local.Clock, branch.Clock) {
		return local.Hash != branch.Hash
	}
	return local.Parent != nil && maps.Equal(local.Parent.Clock, branch.Clock) && local.Parent.Hash != branch.Hash
}

// A follow-only replica can move to an upstream with a different history.
// Only witnesses supported by the authoritative revision survive that switch.
func followerForks(local, remote model.GroupRevision) map[string]model.GroupFork {
	forks := inheritForks(local, remote)
	for id, fork := range forks {
		if !dominates(remote.Clock, fork[0].Clock) || !dominates(remote.Clock, fork[1].Clock) {
			delete(forks, id)
		}
	}
	return forks
}

func (s *Service) checkedGroupState(sh model.Share) (model.GroupState, error) {
	state, err := s.store.GroupState(sh.ReplicaID)
	if err == nil {
		err = validateGroupOffer(sh.ID, state.Records, false)
	}
	if err == nil {
		err = validateGroupOffer(sh.ID, state.Pending, false)
	}
	if err != nil {
		return state, fmt.Errorf("本机文件版本记录无法读取：%w", err)
	}
	return state, nil
}

func joinClock(a, b map[string]uint64) map[string]uint64 {
	c := maps.Clone(a)
	for id, n := range b {
		c[id] = max(c[id], n)
	}
	return c
}

func groupConflictName(name, hash string) (string, error) {
	if !validHex(hash, sha256.Size) {
		return "", errors.New("冲突文件的内容摘要无效")
	}
	ext := path.Ext(name)
	return strings.TrimSuffix(name, ext) + ".polysync-conflict-" + hash[:16] + ext, nil
}

// A path is a causal register. Independent values are joined deterministically,
// preserving the losing content under the same name on every member.
func mergeGroup(shareID string, local, remote model.Revisions) (model.Revisions, []model.PlanConflict, error) {
	target := maps.Clone(local)
	if target == nil {
		target = make(model.Revisions)
	}
	var conflicts []model.PlanConflict
	extra := make(model.Revisions)
	for name, b := range remote {
		a, ok := local[name]
		if !ok {
			target[name] = b
			continue
		}
		ab, ba := dominates(a.Clock, b.Clock), dominates(b.Clock, a.Clock)
		switch {
		case ab && ba && a.Hash != b.Hash:
			return nil, nil, fmt.Errorf("同一文件版本的内容不一致：%s", name)
		case ab:
			continue
		case ba:
			b.Forks = inheritForks(a, b)
			target[name] = b
			continue
		}
		winner, other := a, b
		if b.Hash > a.Hash {
			winner, other = b, a
		}
		winningClock := winner.Clock
		winner.Forks = inheritForks(a, b)
		winner.Clock = joinClock(a.Clock, b.Clock)
		target[name] = winner
		if a.Hash == b.Hash {
			continue
		}
		fork := model.GroupFork{{Hash: other.Hash, Clock: other.Clock}, {Hash: winner.Hash, Clock: winningClock}}
		event, err := forkID(name, fork)
		if err != nil {
			return nil, nil, err
		}
		if winner.Forks == nil {
			winner.Forks = make(map[string]model.GroupFork)
		}
		winner.Forks[conflictID(shareID, event)] = fork
		target[name] = winner
		detail := model.PlanConflict{GroupEvent: event, Path: name, ServerHash: a.Hash, ClientHash: b.Hash, ServerExists: a.Hash != "", ClientExists: b.Hash != "", Kind: "modify-delete"}
		if a.Parent != nil && b.Parent != nil && a.Parent.Hash == b.Parent.Hash && maps.Equal(a.Parent.Clock, b.Parent.Clock) {
			detail.BaseHash = a.Parent.Hash
		}
		if other.Hash != "" {
			detail.Kind = "modify-modify"
			detail.ConflictCopyPath, err = groupConflictName(name, other.Hash)
			if err != nil {
				return nil, nil, err
			}
			other.Forks = nil // A new path has its own causal history.
			other.ConflictOrigin = event
			extra[name] = other
		}
		conflicts = append(conflicts, detail)
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Path < conflicts[j].Path })
	for i, conflict := range conflicts {
		rev, ok := extra[conflict.Path]
		if !ok {
			continue
		}
		first := conflict.ConflictCopyPath
		ext := path.Ext(first)
		for attempt := 1; ; attempt++ {
			name := first
			if attempt > 1 {
				name = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(first, ext), attempt, ext)
			}
			existing, occupied := target[name]
			if occupied && existing.ConflictOrigin != rev.ConflictOrigin {
				continue
			}
			conflicts[i].ConflictCopyPath = name
			if !occupied {
				rev.Path = name
				target[name] = rev
			}
			break
		}
	}
	return target, conflicts, nil
}

func revisionPaths(records model.Revisions) []string { return slices.Sorted(maps.Keys(records)) }

func (s *Service) saveGroupConflicts(share model.Share, conflicts []model.PlanConflict, self, peer model.PairedDevice) error {
	for _, c := range conflicts {
		id := conflictID(share.ID, c.GroupEvent)
		if _, ok, err := s.store.Conflict(id); err != nil {
			return err
		} else if ok {
			continue
		}
		localHash, remoteHash := c.ServerHash, c.ClientHash
		base := c.BaseHash
		if base != "" {
			if _, err := os.Stat(s.store.ObjectPath(base)); errors.Is(err, os.ErrNotExist) {
				base = ""
			} else if err != nil {
				return err
			}
		}
		record := model.Conflict{ID: id, ShareID: share.ID, Path: c.Path, GroupEvent: c.GroupEvent, Kind: c.Kind, BaseHash: base, LocalHash: localHash, RemoteHash: remoteHash, LocalExists: localHash != "", RemoteExists: remoteHash != "", LocalDevice: self.Name, RemoteDevice: peer.Name, ConflictCopyPath: c.ConflictCopyPath, Status: "pending", CreatedAt: time.Now()}
		if err := s.store.SaveConflict(record); err != nil {
			return err
		}
	}
	return nil
}
