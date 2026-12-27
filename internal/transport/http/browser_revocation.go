package http

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
	Version int                                `json:"version"`
	Revoked map[string]persistedRevokedSession `json:"revoked"`
	Cutoff  map[ports.PrincipalID]int64        `json:"cutoff"`
}

func newTaskBrowser(service *Service, basePath string) *taskBrowser {
	b := &taskBrowser{
		service:        service,
		basePath:       basePath,
		revocationPath: service.BrowserRevocationPath,
	}
	if b.revocationPath != "" {
		now := time.Now()
		revoked, cutoff, corrupt := loadBrowserRevocations(b.revocationPath, now.Unix())
		b.revoked = revoked
		b.cutoff = cutoff
		if corrupt {
			b.corruptCutoffNS = now.UnixNano()
		}
	}
	return b
}

func pruneBrowserRevocations(revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64, now int64) {
	lifetimeSec := int64(browserLifetime / time.Second)
	for principal, cut := range cutoff {
		if cut <= 0 || cut/int64(time.Second)+lifetimeSec <= now {
			delete(cutoff, principal)
		}
	}
	for nonce, entry := range revoked {
		if nonce == "" || entry.principal == "" || entry.expiresAt <= now ||
			(cutoff[entry.principal] > 0 && entry.issuedNS <= cutoff[entry.principal]) {
			delete(revoked, nonce)
		}
	}
}

func compactBrowserRevocations(revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64) {
	for len(revoked) >= maxBrowserRevocations {
		// Compact the principal holding the most revocations into a per-principal
		// cutoff so evicted logged-out cookies remain rejected until expiry.
		counts := make(map[ports.PrincipalID]int)
		earliest := make(map[ports.PrincipalID]int64)
		for _, entry := range revoked {
			counts[entry.principal]++
			if prev, ok := earliest[entry.principal]; !ok || entry.issuedNS < prev {
				earliest[entry.principal] = entry.issuedNS
			}
		}
		var victim ports.PrincipalID
		for principal, count := range counts {
			if victim == "" || count > counts[victim] ||
				(count == counts[victim] && (earliest[principal] < earliest[victim] ||
					(earliest[principal] == earliest[victim] && principal < victim))) {
				victim = principal
			}
		}
		if victim == "" {
			return
		}
		if cut := earliest[victim]; cut > cutoff[victim] {
			cutoff[victim] = cut
		}
		for nonce, entry := range revoked {
			if entry.principal == victim && entry.issuedNS <= cutoff[victim] {
				delete(revoked, nonce)
			}
		}
	}
}

func loadBrowserRevocations(path string, now int64) (map[string]revokedSession, map[ports.PrincipalID]int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]revokedSession), make(map[ports.PrincipalID]int64), false
		}
		return make(map[string]revokedSession), make(map[ports.PrincipalID]int64), true
	}
	if info.IsDir() || info.Size() > maxBrowserRevocationBytes {
		return make(map[string]revokedSession), make(map[ports.PrincipalID]int64), true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return make(map[string]revokedSession), make(map[ports.PrincipalID]int64), true
	}
	var doc persistedBrowserRevocations
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Version != browserRevocationFileVersion {
		return make(map[string]revokedSession), make(map[ports.PrincipalID]int64), true
	}
	revoked := make(map[string]revokedSession, len(doc.Revoked))
	cutoff := make(map[ports.PrincipalID]int64, len(doc.Cutoff))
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
	pruneBrowserRevocations(revoked, cutoff, now)
	if len(revoked) > maxBrowserRevocations {
		compactBrowserRevocations(revoked, cutoff)
	}
	return revoked, cutoff, false
}

func saveBrowserRevocations(path string, revoked map[string]revokedSession, cutoff map[ports.PrincipalID]int64) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	doc := persistedBrowserRevocations{
		Version: browserRevocationFileVersion,
		Revoked: make(map[string]persistedRevokedSession, len(revoked)),
		Cutoff:  make(map[ports.PrincipalID]int64, len(cutoff)),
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
		return err
	}
	tmp, err := os.CreateTemp(dir, ".browser-revocations-*.tmp")
	if err != nil {
		return err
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
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
