package runtime

import (
	"crypto/ed25519"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const goTestActivityFile = "go-test-activity.json"

type goTestActivityRecord struct {
	Task       ports.TaskID
	Parent     ports.TaskID
	Run        ports.RunID
	Generation ports.Generation
	Child      ports.ProcessIdentity
	Activity   ports.GoTestActivity
}

type signedGoTestActivity struct {
	Payload   json.RawMessage
	Signature []byte
}

// GoTestActivitySink saves the latest observation in the owning run's private
// directory. The executor signs it with the key published for this stage.
func GoTestActivitySink(root string, binding ports.RunBinding, key ed25519.PrivateKey) func(ports.ProcessIdentity, ports.GoTestActivity) {
	b := binding.Task
	path, err := runDirectory(root, b.ID, binding.RunID)
	if err != nil || b.ParentID == nil || b.Generation == nil || len(key) != ed25519.PrivateKeySize {
		return nil
	}
	parent, generation := *b.ParentID, *b.Generation
	return func(process ports.ProcessIdentity, activity ports.GoTestActivity) {
		payload, err := json.Marshal(goTestActivityRecord{b.ID, parent, binding.RunID, generation, process, activity})
		if err == nil {
			writeGoTestActivity(path, signedGoTestActivity{payload, ed25519.Sign(key, payload)})
		}
	}
}

func writeGoTestActivity(path string, record signedGoTestActivity) {
	tmp, err := os.CreateTemp(path, ".go-test-activity-")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(record)
	if closeErr := tmp.Close(); err == nil && closeErr == nil {
		_ = os.Rename(tmp.Name(), filepath.Join(path, goTestActivityFile))
	}
}

func ReadGoTestActivity(root string, binding ports.ActivityBinding, child ports.ProcessIdentity, key ed25519.PublicKey) *ports.GoTestActivity {
	const maxBytes = 2048
	dir, err := runDirectory(root, binding.Task, binding.Run)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil
	}
	// Pin the owning directory and refuse every symlink below the runtime
	// root, including at the fixed observation filename.
	base, err := unix.Open(root, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(base)
	parent, err := unix.Openat(base, filepath.Base(filepath.Dir(dir)), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(parent)
	run, err := unix.Openat(parent, filepath.Base(dir), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(run)
	fd, err := unix.Openat(run, goTestActivityFile, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	file := os.NewFile(uintptr(fd), goTestActivityFile)
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0077 != 0 ||
		stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 || stat.Size > maxBytes {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	var signed signedGoTestActivity
	if err != nil || len(raw) > maxBytes || json.Unmarshal(raw, &signed) != nil ||
		!ed25519.Verify(key, signed.Payload, signed.Signature) {
		return nil
	}
	var record goTestActivityRecord
	if json.Unmarshal(signed.Payload, &record) != nil ||
		record.Task != binding.Task || record.Parent != binding.Parent || record.Run != binding.Run ||
		record.Generation != binding.Generation || record.Child != child {
		return nil
	}
	return &record.Activity
}
