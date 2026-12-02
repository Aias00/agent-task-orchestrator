package contract

import (
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	tokenPattern = `[A-Za-z0-9][A-Za-z0-9_-]{0,127}`
	aliasPattern = `[A-Za-z0-9][A-Za-z0-9_-]{0,63}`
	keyPattern   = `[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}`
	oidPattern   = `[0-9a-f]{40}(?:[0-9a-f]{24})?`
	modelPattern = `[A-Za-z0-9][A-Za-z0-9_.:/-]*(?:\[[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+(?:,[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+)*\])?`
)

func fullPattern(s string) *regexp.Regexp { return regexp.MustCompile("^" + s + "$") }

var (
	tokenRE = fullPattern(tokenPattern)
	aliasRE = fullPattern(aliasPattern)
	keyRE   = fullPattern(keyPattern)
	oidRE   = fullPattern(oidPattern)
	modelRE = fullPattern(modelPattern)
	shaRE   = fullPattern(`[0-9a-f]{64}`)
	uuidRE  = fullPattern(`[0-9a-f]{32}`)
	idKinds = []string{"task", "run", "request", "notice", "alert", "command", "controller", "node", "input", "claim", "ingress", "op", "workspace", "project", "issue", "dispatch", "attachment", "check", "draft", "template", "view", "resource"}
)

func ValidID(value, kind string) bool {
	s, ok := strings.CutPrefix(value, kind+"-")
	return ok && slices.Contains(idKinds, kind) && uuidRE.MatchString(s)
}

// CommandQuestionID maps a durable ask command to its one local question.
func CommandQuestionID(id ports.CommandID) (ports.RequestID, error) {
	if err := RequireID(string(id), "command"); err != nil {
		return "", err
	}
	return ports.RequestID("request-" + strings.TrimPrefix(string(id), "command-")), nil
}

func RequireID(value, kind string) error {
	if !ValidID(value, kind) {
		return Error(ports.ErrInvalidID, nil)
	}
	return nil
}

func ValidAlias(s string) bool          { return aliasRE.MatchString(s) }
func ValidRequestKey(s string) bool     { return keyRE.MatchString(s) }
func ValidToken(s string) bool          { return tokenRE.MatchString(s) }
func ValidModel(s string) bool          { return len(s) <= 256 && modelRE.MatchString(s) }
func ValidOID(oid ports.GitOID) bool    { return oidRE.MatchString(string(oid)) }
func ValidSHA(digest ports.SHA256) bool { return shaRE.MatchString(string(digest)) }
func ValidProduct(id ports.ProductID) bool {
	s, ok := strings.CutPrefix(string(id), "product-")
	return ok && shaRE.MatchString(s)
}

func NewID(kind string) (string, error) {
	if !slices.Contains(idKinds, kind) {
		return "", Error(ports.ErrInvalidID, nil)
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", Error(ports.ErrInternal, nil)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return kind + "-" + hex.EncodeToString(b[:]), nil
}

func NewParentID() (ports.TaskID, error) {
	// The parent namespace uses UUIDv5 of a random UUIDv4 namespace.
	id, err := NewID("task")
	if err != nil {
		return "", err
	}
	namespace, err := hex.DecodeString(id[len("task-"):])
	if err != nil {
		return "", Error(ports.ErrInternal, nil)
	}
	return ports.TaskID(parentID(namespace)), nil
}

func SHA256(data []byte) ports.SHA256 {
	hash := sha256.Sum256(data)
	return ports.SHA256(hex.EncodeToString(hash[:]))
}

func Digest(value any) (ports.SHA256, error) {
	doc, err := Encode(value)
	if err != nil {
		return "", err
	}
	return SHA256(doc), nil
}

func parentID(namespace []byte) string {
	sum := sha1.Sum(append(namespace, "ato/parent"...))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return "task-" + hex.EncodeToString(sum[:16])
}
