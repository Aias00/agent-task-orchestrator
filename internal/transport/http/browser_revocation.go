package http

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const (
	browserRevocationFileVersion = 1
	maxBrowserRevocationBytes    = 4 << 20
)

type persistedRevokedSession struct {
	Principal ports.PrincipalID `json:"principal"`
	IssuedNS  int64             `json:"issued_ns"`
	ExpiresAt int64             `json:"expires_at"`
}

type persistedBrowserRevocations struct {
	Version        int                                `json:"version"`
	GlobalCutoffNS int64                              `json:"global_cutoff_ns,omitempty"`
	Revoked        map[string]persistedRevokedSession `json:"revoked"`
	Cutoff         map[ports.PrincipalID]int64        `json:"cutoff"`
}

type revocationSnapshot struct {
	revoked        map[string]revokedSession
	cutoff         map[ports.PrincipalID]int64
	globalCutoffNS int64
	modTimeNS      int64
	size           int64
}

func newTaskBrowser(service *Service, basePath string) *taskBrowser {
	b := &taskBrowser{
		service:        service,
		basePath:       basePath,
		revocationPath: service.BrowserRevocationPath,
	}
	if b.revocationPath != "" {
		now := time.Now()
		snap, corrupt := loadBrowserRevocationsLocked(b.revocationPath, now.Unix())
		b.useRevocationSnapshot(snap)
		if corrupt {
			b.recoverRevocationsLocked(snap, now)
		}
	}
	return b
}

func (b *taskBrowser) useRevocationSnapshot(snap revocationSnapshot) {
	b.revoked = snap.revoked
	b.cutoff = snap.cutoff
	b.globalCutoffNS = snap.globalCutoffNS
	b.lastModTimeNS = snap.modTimeNS
	b.lastSize = snap.size
	b.corruptObserved = false
	b.corruptModTimeNS = 0
	b.corruptSize = 0
}

func (b *taskBrowser) persistRevocationsLocked(now time.Time) error {
	if b.revocationPath == "" {
		return nil
	}
	snap, err := mergeAndSaveBrowserRevocations(b.revocationPath, b.revoked, b.cutoff, b.globalCutoffNS,
		b.corruptObserved, b.corruptModTimeNS, b.corruptSize, now)
	if err != nil {
		return err
	}
	b.useRevocationSnapshot(snap)
	return nil
}

// Recover on first observation, both at startup and during a running server's
// refresh. If the rewrite fails, retain the cutoff and file identity in memory
// so the next successful save can preserve the original recovery time.
func (b *taskBrowser) recoverRevocationsLocked(snap revocationSnapshot, now time.Time) {
	b.globalCutoffNS = max(b.globalCutoffNS, now.UnixNano())
	b.corruptObserved = true
	b.corruptModTimeNS = snap.modTimeNS
	b.corruptSize = snap.size
	b.lastModTimeNS = snap.modTimeNS
	b.lastSize = snap.size
	_ = b.persistRevocationsLocked(now)
}

func withRevocationLock(path string, exclusive bool, fn func() error) error {
	dir := filepath.Dir(path)
	if exclusive {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	flags := os.O_CREATE | os.O_RDWR
	f, err := os.OpenFile(path+".lock", flags, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	mode := unix.LOCK_SH
	if exclusive {
		mode = unix.LOCK_EX
	}
	if err := unix.Flock(int(f.Fd()), mode); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	return fn()
}

func pruneBrowserRevocations(revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64, globalCutoffNS *int64, now int64) {
	lifetimeSec := int64(browserLifetime / time.Second)
	if globalCutoffNS != nil && *globalCutoffNS > 0 && *globalCutoffNS/int64(time.Second)+lifetimeSec <= now {
		*globalCutoffNS = 0
	}
	globalCut := int64(0)
	if globalCutoffNS != nil {
		globalCut = *globalCutoffNS
	}
	for principal, cut := range cutoff {
		if cut <= 0 || cut <= globalCut || cut/int64(time.Second)+lifetimeSec <= now {
			delete(cutoff, principal)
		}
	}
	for nonce, entry := range revoked {
		if nonce == "" || entry.principal == "" || entry.expiresAt <= now ||
			(globalCut > 0 && entry.issuedNS <= globalCut) ||
			(cutoff[entry.principal] > 0 && entry.issuedNS <= cutoff[entry.principal]) {
			delete(revoked, nonce)
		}
	}
}

func compactBrowserRevocations(revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64) {
	if len(revoked) < maxBrowserRevocations {
		return
	}
	type nonceEntry struct {
		nonce    string
		issuedNS int64
	}
	buckets := make(map[ports.PrincipalID][]nonceEntry)
	for nonce, entry := range revoked {
		buckets[entry.principal] = append(buckets[entry.principal], nonceEntry{nonce: nonce, issuedNS: entry.issuedNS})
	}
	for principal, entries := range buckets {
		slices.SortFunc(entries, func(a, b nonceEntry) int {
			if a.issuedNS < b.issuedNS {
				return -1
			}
			if a.issuedNS > b.issuedNS {
				return 1
			}
			return 0
		})
		buckets[principal] = entries
	}
	for len(revoked) >= maxBrowserRevocations {
		// Compact the principal holding the most revocations into a per-principal
		// cutoff so evicted logged-out cookies remain rejected until expiry.
		var victim ports.PrincipalID
		victimCount := 0
		var victimEarliest int64
		for principal, entries := range buckets {
			count := len(entries)
			if count == 0 {
				continue
			}
			earliest := entries[0].issuedNS
			if victim == "" || count > victimCount ||
				(count == victimCount && (earliest < victimEarliest ||
					(earliest == victimEarliest && principal < victim))) {
				victim = principal
				victimCount = count
				victimEarliest = earliest
			}
		}
		if victim == "" {
			return
		}
		if victimEarliest > cutoff[victim] {
			cutoff[victim] = victimEarliest
		}
		cut := cutoff[victim]
		entries := buckets[victim]
		i := 0
		for i < len(entries) && entries[i].issuedNS <= cut {
			delete(revoked, entries[i].nonce)
			i++
		}
		if i >= len(entries) {
			delete(buckets, victim)
		} else {
			buckets[victim] = entries[i:]
		}
	}
}

func mergeBrowserRevocations(dstRevoked map[string]revokedSession, dstCutoff map[ports.PrincipalID]int64, dstGlobal *int64,
	srcRevoked map[string]revokedSession, srcCutoff map[ports.PrincipalID]int64, srcGlobal int64) {
	if dstGlobal != nil && srcGlobal > *dstGlobal {
		*dstGlobal = srcGlobal
	}
	for principal, cut := range srcCutoff {
		if cut > dstCutoff[principal] {
			dstCutoff[principal] = cut
		}
	}
	for nonce, entry := range srcRevoked {
		if prev, ok := dstRevoked[nonce]; !ok || entry.expiresAt > prev.expiresAt {
			dstRevoked[nonce] = entry
		}
	}
}

func loadBrowserRevocationsUnlocked(path string, now int64) (revocationSnapshot, bool) {
	empty := revocationSnapshot{
		revoked: make(map[string]revokedSession),
		cutoff:  make(map[ports.PrincipalID]int64),
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, false
		}
		return empty, true
	}
	if info.IsDir() || info.Size() > maxBrowserRevocationBytes {
		empty.modTimeNS = info.ModTime().UnixNano()
		empty.size = info.Size()
		return empty, true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		empty.modTimeNS = info.ModTime().UnixNano()
		empty.size = info.Size()
		return empty, true
	}
	var doc persistedBrowserRevocations
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Version != browserRevocationFileVersion {
		empty.modTimeNS = info.ModTime().UnixNano()
		empty.size = info.Size()
		return empty, true
	}
	revoked := make(map[string]revokedSession, len(doc.Revoked))
	cutoff := make(map[ports.PrincipalID]int64, len(doc.Cutoff))
	globalCutoffNS := doc.GlobalCutoffNS
	if globalCutoffNS < 0 {
		empty.modTimeNS = info.ModTime().UnixNano()
		empty.size = info.Size()
		return empty, true
	}
	for principal, cut := range doc.Cutoff {
		if principal != "" && cut > 0 {
			cutoff[principal] = cut
		}
	}
	for nonce, entry := range doc.Revoked {
		if nonce == "" || entry.Principal == "" || entry.ExpiresAt <= now {
			continue
		}
		revoked[nonce] = revokedSession{
			principal: entry.Principal,
			issuedNS:  entry.IssuedNS,
			expiresAt: entry.ExpiresAt,
		}
	}
	pruneBrowserRevocations(revoked, cutoff, &globalCutoffNS, now)
	if len(revoked) > maxBrowserRevocations {
		compactBrowserRevocations(revoked, cutoff)
	}
	return revocationSnapshot{
		revoked:        revoked,
		cutoff:         cutoff,
		globalCutoffNS: globalCutoffNS,
		modTimeNS:      info.ModTime().UnixNano(),
		size:           info.Size(),
	}, false
}

func loadBrowserRevocationsLocked(path string, now int64) (revocationSnapshot, bool) {
	var snap revocationSnapshot
	var corrupt bool
	err := withRevocationLock(path, false, func() error {
		snap, corrupt = loadBrowserRevocationsUnlocked(path, now)
		return nil
	})
	if err != nil {
		// If the parent directory does not exist yet on first run, treat as empty.
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			return revocationSnapshot{
				revoked: make(map[string]revokedSession),
				cutoff:  make(map[ports.PrincipalID]int64),
			}, false
		}
		return loadBrowserRevocationsUnlocked(path, now)
	}
	return snap, corrupt
}

func saveBrowserRevocationsUnlocked(path string, revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64, globalCutoffNS int64) (int64, int64, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, 0, err
	}
	doc := persistedBrowserRevocations{
		Version:        browserRevocationFileVersion,
		GlobalCutoffNS: globalCutoffNS,
		Revoked:        make(map[string]persistedRevokedSession, len(revoked)),
		Cutoff:         make(map[ports.PrincipalID]int64, len(cutoff)),
	}
	for nonce, entry := range revoked {
		doc.Revoked[nonce] = persistedRevokedSession{
			Principal: entry.principal,
			IssuedNS:  entry.issuedNS,
			ExpiresAt: entry.expiresAt,
		}
	}
	for principal, cut := range cutoff {
		if cut > 0 {
			doc.Cutoff[principal] = cut
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return 0, 0, err
	}
	tmp, err := os.CreateTemp(dir, ".browser-revocations-*.tmp")
	if err != nil {
		return 0, 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, 0, err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return 0, 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, 0, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return 0, 0, err
	}
	cleanup = false
	info, err := os.Stat(path)
	if err != nil {
		return 0, int64(len(raw)), nil
	}
	return info.ModTime().UnixNano(), info.Size(), nil
}

// mergeAndSaveBrowserRevocations coordinates independent writers with an exclusive
// file lock, merging on-disk updates before atomically writing the combined state.
func mergeAndSaveBrowserRevocations(path string, memRevoked map[string]revokedSession, memCutoff map[ports.PrincipalID]int64,
	memGlobalCutoffNS int64, corruptObserved bool, corruptModTimeNS, corruptSize int64, now time.Time) (revocationSnapshot, error) {
	var out revocationSnapshot
	err := withRevocationLock(path, true, func() error {
		disk, corrupt := loadBrowserRevocationsUnlocked(path, now.Unix())
		mergedRevoked := make(map[string]revokedSession, len(disk.revoked)+len(memRevoked))
		mergedCutoff := make(map[ports.PrincipalID]int64, len(disk.cutoff)+len(memCutoff))
		mergedGlobal := disk.globalCutoffNS
		knownCorruption := corruptObserved && memGlobalCutoffNS > 0 &&
			disk.modTimeNS == corruptModTimeNS && disk.size == corruptSize
		if corrupt && !knownCorruption {
			mergedGlobal = max(mergedGlobal, now.UnixNano())
		}
		mergeBrowserRevocations(mergedRevoked, mergedCutoff, &mergedGlobal, disk.revoked, disk.cutoff, disk.globalCutoffNS)
		mergeBrowserRevocations(mergedRevoked, mergedCutoff, &mergedGlobal, memRevoked, memCutoff, memGlobalCutoffNS)
		pruneBrowserRevocations(mergedRevoked, mergedCutoff, &mergedGlobal, now.Unix())
		if len(mergedRevoked) > maxBrowserRevocations {
			compactBrowserRevocations(mergedRevoked, mergedCutoff)
		}
		modNS, size, err := saveBrowserRevocationsUnlocked(path, mergedRevoked, mergedCutoff, mergedGlobal)
		if err != nil {
			return err
		}
		out = revocationSnapshot{
			revoked:        mergedRevoked,
			cutoff:         mergedCutoff,
			globalCutoffNS: mergedGlobal,
			modTimeNS:      modNS,
			size:           size,
		}
		return nil
	})
	return out, err
}

func (b *taskBrowser) syncFromDiskLocked(now time.Time) {
	if b.revocationPath == "" {
		return
	}
	info, err := os.Stat(b.revocationPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		b.globalCutoffNS = max(b.globalCutoffNS, now.UnixNano())
		return
	}
	if info.ModTime().UnixNano() == b.lastModTimeNS && info.Size() == b.lastSize {
		return
	}
	snap, corrupt := loadBrowserRevocationsLocked(b.revocationPath, now.Unix())
	if corrupt {
		b.recoverRevocationsLocked(snap, now)
		return
	}
	if b.revoked == nil {
		b.revoked = make(map[string]revokedSession)
	}
	if b.cutoff == nil {
		b.cutoff = make(map[ports.PrincipalID]int64)
	}
	mergeBrowserRevocations(b.revoked, b.cutoff, &b.globalCutoffNS, snap.revoked, snap.cutoff, snap.globalCutoffNS)
	pruneBrowserRevocations(b.revoked, b.cutoff, &b.globalCutoffNS, now.Unix())
	if len(b.revoked) > maxBrowserRevocations {
		compactBrowserRevocations(b.revoked, b.cutoff)
	}
	b.lastModTimeNS = snap.modTimeNS
	b.lastSize = snap.size
	b.corruptObserved = false
	b.corruptModTimeNS = 0
	b.corruptSize = 0
}
