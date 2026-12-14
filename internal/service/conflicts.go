package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"polysync/internal/model"
	"polysync/internal/syncer"
)

const maxMergeTextSize = 5 << 20

type ConflictContent struct {
	Conflict  model.Conflict `json:"conflict"`
	ShareName string         `json:"shareName,omitempty"`
	Text      bool           `json:"text"`
	Base      string         `json:"base,omitempty"`
	Local     string         `json:"local,omitempty"`
	Remote    string         `json:"remote,omitempty"`
	Merged    string         `json:"merged,omitempty"`
}

func (s *Service) cacheObjects(volume *syncVolume, entries []model.Entry) error {
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if _, dup := seen[entry.Hash]; dup {
			continue
		}
		seen[entry.Hash] = struct{}{}
		if err := s.store.PutObject(volume.dir, entry); err != nil {
			if changed := volume.check(); changed != nil {
				return changed
			}
			return fmt.Errorf("cache object %s: %w", entry.Path, err)
		}
	}
	return volume.check()
}

func (s *Service) savePlanConflicts(share model.Share, plan model.Plan, localIsServer bool, localDevice, remoteDevice string) error {
	for _, detail := range plan.ConflictDetails {
		localHash, remoteHash := detail.ClientHash, detail.ServerHash
		localExists, remoteExists := detail.ClientExists, detail.ServerExists
		if localIsServer {
			localHash, remoteHash = detail.ServerHash, detail.ClientHash
			localExists, remoteExists = detail.ServerExists, detail.ClientExists
		}
		idHash := sha256.Sum256([]byte(share.ID + "\x00" + detail.Path + "\x00" + detail.BaseHash + "\x00" + detail.ServerHash + "\x00" + detail.ClientHash))
		conflict := model.Conflict{
			ID: hex.EncodeToString(idHash[:16]), ShareID: share.ID, Path: detail.Path, Kind: detail.Kind,
			BaseHash: detail.BaseHash, LocalHash: localHash, RemoteHash: remoteHash,
			LocalExists: localExists, RemoteExists: remoteExists, LocalDevice: localDevice, RemoteDevice: remoteDevice,
			ConflictCopyPath: detail.ConflictCopyPath, Status: "pending", CreatedAt: time.Now(),
		}
		if err := s.store.SaveConflict(conflict); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) autoResolveConflicts(shareID string, entries []model.Entry) error {
	conflicts, err := s.store.ShareConflicts(shareID)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	paths := make(map[string]bool, len(entries))
	for _, entry := range entries {
		paths[entry.Path] = true
	}
	for _, conflict := range conflicts {
		if conflict.ShareID != shareID || conflict.Status != "pending" || conflict.ConflictCopyPath == "" || paths[conflict.ConflictCopyPath] {
			continue
		}
		conflict.Status = "resolved"
		conflict.ResolvedAt = time.Now()
		if err := s.store.SaveConflict(conflict); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) resolvedConflictIDs(shareID string) []string {
	conflicts, _ := s.store.ShareConflicts(shareID)
	var result []string
	for _, conflict := range conflicts {
		if conflict.ShareID == shareID && conflict.Status == "resolved" {
			result = append(result, conflict.ID)
		}
	}
	return result
}

func (s *Service) markConflictsResolved(shareID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	known := sortedIDs(slices.Clone(ids))
	records, err := s.store.ShareConflicts(shareID)
	if err != nil {
		return err
	}
	for _, conflict := range records {
		if conflict.ShareID != shareID || conflict.Status != "pending" {
			continue
		}
		if _, ok := slices.BinarySearch(known, conflict.ID); !ok {
			continue
		}
		conflict.Status = "resolved"
		conflict.ResolvedAt = time.Now()
		if err := s.store.SaveConflict(conflict); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ConflictContent(id string) (ConflictContent, error) {
	conflict, exists, err := s.store.Conflict(id)
	if err != nil {
		return ConflictContent{}, err
	}
	if !exists {
		return ConflictContent{}, errors.New("冲突不存在")
	}
	base, baseOK := s.readTextObject(conflict.BaseHash)
	local, localOK := s.readTextObject(conflict.LocalHash)
	remote, remoteOK := s.readTextObject(conflict.RemoteHash)
	text := (conflict.BaseHash == "" || baseOK) && (!conflict.LocalExists || localOK) && (!conflict.RemoteExists || remoteOK)
	content := ConflictContent{Conflict: conflict, Text: text}
	if share, ok := s.store.Share(conflict.ShareID); ok {
		content.ShareName = share.Name
	}
	if text {
		content.Base, content.Local, content.Remote = base, local, remote
		content.Merged = defaultMerge(base, local, remote, conflict.LocalDevice, conflict.RemoteDevice)
	}
	return content, nil
}

func (s *Service) ResolveConflict(ctx context.Context, id, choice, merged string) error {
	if err := s.beginSyncWork(); err != nil {
		return err
	}
	defer s.endSyncWork()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	conflict, exists, err := s.store.Conflict(id)
	if err != nil || !exists {
		if err != nil {
			return err
		}
		return errors.New("冲突不存在")
	}
	if conflict.Status != "pending" {
		return errors.New("冲突已经解决")
	}
	share, exists := s.store.Share(conflict.ShareID)
	if !exists {
		return errors.New("同步空间不存在")
	}
	lock := s.lockFor(share.ID)
	if !lock.TryLock() {
		return ErrBusy
	}
	syncAfter := false
	defer func() {
		lock.Unlock()
		if syncAfter {
			go func() { _ = s.SyncShare(s.ctx, share.ID, true) }()
		}
	}()
	// Re-read under the same lock used by synchronization and other resolutions.
	conflict, exists, err = s.store.Conflict(id)
	if err != nil {
		return err
	}
	if !exists || conflict.Status != "pending" {
		return errors.New("冲突已经解决或不存在")
	}
	if share.LocalRole != "" {
		share, exists = s.store.Share(share.ID)
		if !exists || share.State != "active" || (share.LocalRole == model.RoleFollower && (len(share.Members) != 1 || !share.Members[0].AllowWriteBack)) {
			return errors.New("当前文件夹没有回传权限")
		}
		state, err := s.checkedGroupState(share)
		if err != nil {
			return err
		}
		if slices.Contains(state.Resolved, id) {
			return errors.New("冲突已经解决")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, volume, err := s.openVolume(ctx, share, false)
	if err != nil {
		return err
	}
	defer volume.dir.Close()
	historyRoot := filepath.Join(s.store.Dir(), "history", share.ID)
	// A stale group dialog must not overwrite an edit saved after the fork,
	// including during a session that applied files but lost its final ack.
	remove := func(path, expected string) error {
		if conflict.GroupEvent == "" {
			return syncer.DeleteFileContext(ctx, share.Path, path, historyRoot)
		}
		err := syncer.ValidateRelativePath(path)
		if err != nil {
			return err
		}
		if _, err = volume.dir.Lstat(filepath.FromSlash(path)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return syncer.DeletePlannedFile(ctx, share.Path, path, historyRoot, expected)
	}
	winner := max(conflict.LocalHash, conflict.RemoteHash)
	fileMode := uint32(0o644)
	if info, err := volume.dir.Lstat(filepath.FromSlash(conflict.Path)); err == nil && info.Mode().IsRegular() {
		if perm := uint32(info.Mode().Perm()); perm != 0 {
			fileMode = perm
		}
	}
	write := func(input io.Reader, size int64, hash string) error {
		if conflict.GroupEvent == "" {
			return syncer.WriteResolvedStream(ctx, share.Path, conflict.Path, historyRoot, input, size, hash, os.FileMode(fileMode))
		}
		entry := model.Entry{Path: conflict.Path, Size: size, Hash: hash, Mode: fileMode, ModTime: time.Now().UnixNano()}
		return syncer.InstallPlannedContent(ctx, share.Path, historyRoot, entry, winner, func(dst io.Writer, n int64) error { _, e := io.CopyN(dst, input, n); return e })
	}
	switch choice {
	case "delete":
		if err := remove(conflict.Path, winner); err != nil {
			return err
		}
	case "local", "remote":
		hash := conflict.LocalHash
		exists := conflict.LocalExists
		if choice == "remote" {
			hash, exists = conflict.RemoteHash, conflict.RemoteExists
		}
		if !exists {
			if err := remove(conflict.Path, winner); err != nil {
				return err
			}
			break
		}
		input, err := os.Open(s.store.ObjectPath(hash))
		if err != nil {
			return errors.New("冲突版本内容不可用")
		}
		defer input.Close()
		info, err := input.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("冲突版本不是普通文件")
		}
		if err := write(input, info.Size(), hash); err != nil {
			return err
		}
	case "merged":
		if len(merged) > maxMergeTextSize || !utf8.ValidString(merged) || strings.ContainsRune(merged, '\x00') {
			return errors.New("合并结果不是受支持的文本文件")
		}
		digest := sha256.Sum256([]byte(merged))
		if err := write(strings.NewReader(merged), int64(len(merged)), hex.EncodeToString(digest[:])); err != nil {
			return err
		}
	default:
		return errors.New("未知的冲突解决方式")
	}
	if conflict.ConflictCopyPath != "" {
		if err := remove(conflict.ConflictCopyPath, min(conflict.LocalHash, conflict.RemoteHash)); err != nil {
			return err
		}
	}
	if err := volume.check(); err != nil {
		return err
	}
	conflict.Status = "resolved"
	conflict.ResolvedAt = time.Now()
	if err := s.store.SaveConflict(conflict); err != nil {
		return err
	}
	s.log("success", share.ID, "已解决冲突 “"+conflict.Path+"”")
	syncAfter = true
	return nil
}

func (s *Service) readTextObject(hash string) (string, bool) {
	if hash == "" {
		return "", true
	}
	input, err := os.Open(s.store.ObjectPath(hash))
	if err != nil {
		return "", false
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || info.Size() > maxMergeTextSize {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(input, maxMergeTextSize+1))
	if err != nil || len(data) > maxMergeTextSize || !utf8.Valid(data) || strings.ContainsRune(string(data), '\x00') {
		return "", false
	}
	return string(data), true
}

func defaultMerge(base, local, remote, localName, remoteName string) string {
	if local == remote {
		return local
	}
	if local == base {
		return remote
	}
	if remote == base {
		return local
	}
	if base == "" {
		return mergeWithoutBase(local, remote, localName, remoteName)
	}
	baseLines := splitKeepLines(base)
	localLines := splitKeepLines(local)
	remoteLines := splitKeepLines(remote)
	localMap, localOK := lcsAnchors(baseLines, localLines)
	if !localOK {
		return mergeWithoutBase(local, remote, localName, remoteName)
	}
	remoteMap, remoteOK := lcsAnchors(baseLines, remoteLines)
	if !remoteOK {
		return mergeWithoutBase(local, remote, localName, remoteName)
	}
	var out strings.Builder
	bPos, lPos, rPos := 0, 0, 0
	for bPos <= len(baseLines) {
		nextB := bPos
		for nextB < len(baseLines) && (localMap[nextB] < 0 || remoteMap[nextB] < 0) {
			nextB++
		}
		lEnd, rEnd := len(localLines), len(remoteLines)
		if nextB < len(baseLines) {
			lEnd, rEnd = localMap[nextB], remoteMap[nextB]
		}
		bChunk := baseLines[bPos:nextB]
		lChunk := localLines[lPos:lEnd]
		rChunk := remoteLines[rPos:rEnd]
		switch {
		case slices.Equal(lChunk, rChunk):
			writeLines(&out, lChunk)
		case slices.Equal(lChunk, bChunk):
			writeLines(&out, rChunk)
		case slices.Equal(rChunk, bChunk):
			writeLines(&out, lChunk)
		default:
			writeConflictBlock(&out, strings.Join(lChunk, ""), strings.Join(rChunk, ""), localName, remoteName)
		}
		if nextB >= len(baseLines) {
			break
		}
		out.WriteString(baseLines[nextB])
		bPos = nextB + 1
		lPos = lEnd + 1
		rPos = rEnd + 1
	}
	return out.String()
}

func mergeWithoutBase(local, remote, localName, remoteName string) string {
	lLines := splitKeepLines(local)
	rLines := splitKeepLines(remote)
	prefix := 0
	for prefix < len(lLines) && prefix < len(rLines) && lLines[prefix] == rLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(lLines)-prefix && suffix < len(rLines)-prefix && lLines[len(lLines)-1-suffix] == rLines[len(rLines)-1-suffix] {
		suffix++
	}
	var out strings.Builder
	writeLines(&out, lLines[:prefix])
	writeConflictBlock(&out, strings.Join(lLines[prefix:len(lLines)-suffix], ""), strings.Join(rLines[prefix:len(rLines)-suffix], ""), localName, remoteName)
	writeLines(&out, lLines[len(lLines)-suffix:])
	return out.String()
}

func splitKeepLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.SplitAfter(text, "\n")
}

func writeLines(out *strings.Builder, lines []string) {
	for _, line := range lines {
		out.WriteString(line)
	}
}

func writeConflictBlock(out *strings.Builder, local, remote, localName, remoteName string) {
	out.WriteString("<<<<<<< " + localName + "\n")
	out.WriteString(local)
	out.WriteString(ensureNewline(local))
	out.WriteString("=======\n")
	out.WriteString(remote)
	out.WriteString(ensureNewline(remote))
	out.WriteString(">>>>>>> " + remoteName + "\n")
}

// lcsAnchors maps each index in base to its matched index in target, or -1.
// Common prefix and suffix lines are anchored in O(N) before running bounded DP on the changed interior.
func lcsAnchors(base, target []string) ([]int, bool) {
	const maxLCSCells = 4_000_000
	n, m := len(base), len(target)
	anchors := make([]int, n)
	for i := range anchors {
		anchors[i] = -1
	}
	prefix := 0
	for prefix < n && prefix < m && base[prefix] == target[prefix] {
		anchors[prefix] = prefix
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && base[n-1-suffix] == target[m-1-suffix] {
		anchors[n-1-suffix] = m - 1 - suffix
		suffix++
	}
	bMid := base[prefix : n-suffix]
	tMid := target[prefix : m-suffix]
	bn, tm := len(bMid), len(tMid)
	if bn == 0 || tm == 0 {
		return anchors, true
	}
	if int64(bn)*int64(tm) > maxLCSCells {
		return nil, false
	}
	dp := make([]int32, (bn+1)*(tm+1))
	stride := tm + 1
	for i := bn - 1; i >= 0; i-- {
		row := i * stride
		nextRow := (i + 1) * stride
		for j := tm - 1; j >= 0; j-- {
			if bMid[i] == tMid[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else if dp[nextRow+j] >= dp[row+j+1] {
				dp[row+j] = dp[nextRow+j]
			} else {
				dp[row+j] = dp[row+j+1]
			}
		}
	}
	for i, j := 0, 0; i < bn && j < tm; {
		if bMid[i] == tMid[j] {
			anchors[prefix+i] = prefix + j
			i++
			j++
		} else if dp[(i+1)*stride+j] >= dp[i*stride+j+1] {
			i++
		} else {
			j++
		}
	}
	return anchors, true
}

func ensureNewline(value string) string {
	if value == "" || strings.HasSuffix(value, "\n") {
		return ""
	}
	return "\n"
}
