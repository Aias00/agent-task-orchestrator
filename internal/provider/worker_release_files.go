package provider

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

const (
	maxWorkerArtifact = 512 << 20
	maxWorkerExpanded = 2 << 30
	maxReleaseEntries = 100000
)

type WorkerReleaseConfig struct {
	Manifest    string `json:"manifest"`
	AllowRemote bool   `json:"allow_remote,omitempty"`
	// AdoptPins replaces executable overrides only for these providers after
	// operations has explicitly delegated selection to ATO.
	AdoptPins []ports.ProviderKind `json:"adopt_pins,omitempty"`
}

type workerRelease struct {
	Provider ports.ProviderKind `json:"provider"`
	Version  string             `json:"version"`
	OS       string             `json:"os"`
	Arch     string             `json:"arch"`
	SHA      ports.SHA256       `json:"sha256"`
	File     string             `json:"file,omitempty"`
	URL      string             `json:"url,omitempty"`
}

func workerReleaseEntrypoint(kind ports.ProviderKind) string {
	if kind == ports.ProviderCursor {
		return "bin/cursor-agent"
	}
	return "bin/" + string(kind)
}

func readWorkerReleases(cfg WorkerReleaseConfig) ([]workerRelease, error) {
	var catalog struct {
		Version  int             `json:"version"`
		Releases []workerRelease `json:"releases"`
	}
	if cfg.Manifest == "" {
		return nil, os.ErrNotExist
	}
	if !filepath.IsAbs(cfg.Manifest) || readReleaseJSON(cfg.Manifest, 256<<10, &catalog) != nil ||
		catalog.Version != 1 || len(catalog.Releases) > 256 {
		return nil, os.ErrInvalid
	}
	seen := map[[4]string]bool{}
	count := map[ports.ProviderKind]int{}
	var matching []workerRelease
	for _, r := range catalog.Releases {
		key := [4]string{string(r.Provider), r.Version, r.OS, r.Arch}
		if seen[key] || !contract.ManagedWorker(r.Provider) || !contract.ExactWorkerVersion(r.Version) || !contract.ValidSHA(r.SHA) ||
			(r.OS != "darwin" && r.OS != "linux") || (r.Arch != "arm64" && r.Arch != "amd64") ||
			(r.File == "") == (r.URL == "") {
			return nil, os.ErrInvalid
		}
		seen[key] = true
		if r.File != "" && (!validReleasePath(r.File) || strings.ContainsRune(r.File, '/')) {
			return nil, os.ErrInvalid
		}
		if r.URL != "" && !validReleaseURL(r.URL) {
			return nil, os.ErrInvalid
		}
		if r.OS == runtime.GOOS && r.Arch == runtime.GOARCH {
			count[r.Provider]++
			if count[r.Provider] > 32 {
				return nil, os.ErrInvalid
			}
			matching = append(matching, r)
		}
	}
	return matching, nil
}

func validReleaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && u.Hostname() != "" &&
		u.User == nil && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery && u.Opaque == ""
}

func validReleasePath(name string) bool {
	return len(name) <= 512 && name != "." && !strings.HasPrefix(name, "/") &&
		path.Clean(name) == name && name != ".." && !strings.HasPrefix(name, "../") &&
		!strings.ContainsRune(name, '\\') &&
		strings.IndexFunc(name, func(r rune) bool { return r < 32 || r == 127 }) == -1
}

func openReleaseFile(name string, limit int64) (*os.File, error) {
	fd, err := unix.Open(name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		st.Mode&0022 != 0 || st.Nlink != 1 || st.Size > limit || st.Uid != 0 && int(st.Uid) != os.Geteuid() {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}

func readReleaseJSON(name string, limit int64, dst any) error {
	f, err := openReleaseFile(name, limit)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return os.ErrInvalid
	}
	if _, err := (contract.Codec{}).StrictObject(raw, ports.ErrInvalidJSON); err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func fetchWorkerRelease(ctx context.Context, cfg WorkerReleaseConfig, r workerRelease, dst *os.File) string {
	var source io.ReadCloser
	if r.File != "" {
		f, err := openReleaseFile(filepath.Join(filepath.Dir(cfg.Manifest), r.File), maxWorkerArtifact)
		if err != nil {
			return "fetch"
		}
		source = f
	} else {
		// The local manifest is the allowlist. Use system TLS validation with
		// no ambient proxy, authorization, cookies, or redirects.
		transport := &http.Transport{ResponseHeaderTimeout: 15 * time.Second}
		defer transport.CloseIdleConnections()
		client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
		if err != nil {
			return "fetch"
		}
		req.Header.Set("Accept-Encoding", "identity")
		res, err := client.Do(req)
		if err != nil {
			return "fetch"
		}
		if res.StatusCode != http.StatusOK || res.ContentLength > maxWorkerArtifact {
			res.Body.Close()
			return "fetch"
		}
		source = res.Body
	}
	defer source.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(releaseReader{ctx, source}, maxWorkerArtifact+1))
	if err != nil || n > maxWorkerArtifact {
		return "fetch"
	}
	if hex.EncodeToString(hash.Sum(nil)) != string(r.SHA) {
		return "digest"
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return "fetch"
	}
	return ""
}

type releaseReader struct {
	ctx context.Context
	in  io.Reader
}

func (r releaseReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(b)
}

func extractWorkerRelease(ctx context.Context, f *os.File, destination string) error {
	z, err := gzip.NewReader(releaseReader{ctx, f})
	if err != nil {
		return err
	}
	defer z.Close()
	expanded := &io.LimitedReader{R: z, N: maxWorkerExpanded + 1}
	a := tar.NewReader(expanded)
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	for count := 0; ; count++ {
		h, err := a.Next()
		if errors.Is(err, io.EOF) {
			// Consume the gzip trailer and reject concatenated tar content.
			var padding [4096]byte
			for {
				n, err := expanded.Read(padding[:])
				for _, b := range padding[:n] {
					if b != 0 {
						return os.ErrInvalid
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) && expanded.N > 0 {
						return syncWorkerDirectories(destination)
					}
					return os.ErrInvalid
				}
			}
		}
		if err != nil || count >= maxReleaseEntries || expanded.N <= 0 {
			return os.ErrInvalid
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
			if name == "" && (h.Name == "./" || h.Name == ".") {
				continue
			}
			if !validReleasePath(name) || root.MkdirAll(name, 0700) != nil {
				return os.ErrInvalid
			}
			continue
		}
		if h.Typeflag != tar.TypeReg || !validReleasePath(name) || h.Mode&07000 != 0 ||
			h.Linkname != "" || h.Size >= expanded.N {
			return os.ErrInvalid
		}
		for k := range h.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse") {
				return os.ErrInvalid
			}
		}
		if err := root.MkdirAll(path.Dir(name), 0700); err != nil {
			return err
		}
		mode := os.FileMode(0600)
		if h.Mode&0111 != 0 {
			mode = 0700
		}
		out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, a)
		if err == nil {
			err = out.Sync()
		}
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
}

func syncWorkerDirectories(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			return syncWorkerDirectory(path)
		}
		return err
	})
}

func syncWorkerDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
