package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func readCloseout(path, digest string) (*sqlite.UpgradeCloseout, error) {
	bad := &ports.APIError{Code: ports.ErrUsage, Message: "Expected a reviewed closeout and evidence file matching their SHA-256 digests."}
	if !contract.ValidSHA(ports.SHA256(digest)) {
		return nil, bad
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, bad
	}
	f, err := openRegularNoFollow(path)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, bad
	}
	const limit = 8 << 20
	raw, err := platform.ReadRegular(f, limit)
	sum := sha256.Sum256(raw)
	if err != nil || len(raw) > limit || hex.EncodeToString(sum[:]) != digest {
		return nil, bad
	}
	var review sqlite.UpgradeCloseout
	if json.Unmarshal(raw, &review) != nil || !filepath.IsLocal(review.EvidenceFile) || filepath.Base(review.EvidenceFile) != review.EvidenceFile {
		return nil, bad
	}
	evidence, err := openRegularNoFollow(filepath.Join(filepath.Dir(path), review.EvidenceFile))
	if err != nil {
		return nil, bad
	}
	defer evidence.Close()
	if st, err := evidence.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, bad
	}
	h := sha256.New()
	if _, err := io.Copy(h, evidence); err != nil || hex.EncodeToString(h.Sum(nil)) != string(review.EvidenceSHA) {
		return nil, bad
	}
	return &review, nil
}

// Use the candidate's read-only stores so a schema mismatch is discovered before drain.
func runUpgradePreflight(ctx context.Context, opts Options, args []string) int {
	fs := flag.NewFlagSet("upgrade-preflight", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	path := fs.String("closeout", "", "reviewed local closeout JSON")
	sha := fs.String("sha256", "", "operator-pinned SHA-256 of the closeout")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*path == "") != (*sha == "") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	var review *sqlite.UpgradeCloseout
	var err error
	if *path != "" {
		review, err = readCloseout(*path, *sha)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	report, err := host.UpgradePreflight(ctx, review)
	return emitValue(opts, report, err)
}
