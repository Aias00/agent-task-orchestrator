package webhook

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
)

const (
	feishuEvent     = "im.message.receive_v1"
	signatureHeader = "X-Lark-Signature"
	timestampHeader = "X-Lark-Request-Timestamp"
	nonceHeader     = "X-Lark-Request-Nonce"
	signatureSkew   = 5 * time.Minute
)

var (
	errUnverified = errors.New("request could not be verified")
	errEvent      = errors.New("invalid event")
	mentionKey    = regexp.MustCompile(`^@_user_[1-9][0-9]*`)
)

type feishuAdapter struct {
	tenant          string
	app             string
	bot             string
	encryptKey      string
	tokenDigest     [sha256.Size]byte
	messaging       bool
	groupUsers      map[string]projectGroup
	openPrivate     bool
	openChats       bool
	acceptGroupText bool
	conversation    bool
	isOperation     func(string) bool
}

func newFeishu(tenant, app, bot, key, token string) feishuAdapter {
	return feishuAdapter{tenant: tenant, app: app, bot: bot, encryptKey: key, tokenDigest: sha256.Sum256([]byte(token))}
}

type feishuEnvelope struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Token     string `json:"token"`
	Schema    string `json:"schema"`
	Header    struct {
		Type   string `json:"event_type"`
		App    string `json:"app_id"`
		Tenant string `json:"tenant_key"`
	} `json:"header"`
	Event struct {
		Sender struct {
			Type   string `json:"sender_type"`
			Tenant string `json:"tenant_key"`
			ID     struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
		Message struct {
			ID       string          `json:"message_id"`
			Parent   string          `json:"parent_id"`
			Root     string          `json:"root_id"`
			Chat     string          `json:"chat_id"`
			ChatType string          `json:"chat_type"`
			Type     string          `json:"message_type"`
			Content  string          `json:"content"`
			Mentions []feishuMention `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

type feishuMention struct {
	Key    string `json:"key"`
	Tenant string `json:"tenant_key"`
	ID     struct {
		OpenID string `json:"open_id"`
	} `json:"id"`
}

func (a feishuAdapter) decode(headers http.Header, raw []byte, now time.Time) (delivery, error) {
	signed := len(headers.Values(signatureHeader)) != 0
	if signed && !a.validSignature(headers, raw, now) {
		return delivery{}, errUnverified
	}
	var wrapper struct {
		Encrypt string `json:"encrypt"`
	}
	if !decodeObject(raw, &wrapper) || wrapper.Encrypt == "" {
		return delivery{}, errUnverified
	}
	plain, err := decryptFeishu(a.encryptKey, wrapper.Encrypt)
	if err != nil {
		return delivery{}, errUnverified
	}
	var envelope feishuEnvelope
	if !decodeObject(plain, &envelope) {
		return delivery{}, errUnverified
	}
	if envelope.Type == "url_verification" {
		digest := sha256.Sum256([]byte(envelope.Token))
		if subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) != 1 ||
			envelope.Challenge == "" || len(envelope.Challenge) > 1024 {
			return delivery{}, errUnverified
		}
		return delivery{challenge: map[string]string{"challenge": envelope.Challenge}}, nil
	}
	if !signed {
		return delivery{}, errUnverified
	}
	return a.normalize(envelope)
}

func (a feishuAdapter) validSignature(headers http.Header, raw []byte, now time.Time) bool {
	timestamps := headers.Values(timestampHeader)
	nonces := headers.Values(nonceHeader)
	signatures := headers.Values(signatureHeader)
	if len(timestamps) != 1 || len(nonces) != 1 || len(signatures) != 1 ||
		len(timestamps[0]) > 16 || !visible(nonces[0], 128) || strings.Contains(nonces[0], ",") ||
		len(signatures[0]) != sha256.Size*2 {
		return false
	}
	stamp, err := strconv.ParseInt(timestamps[0], 10, 64)
	window := int64(signatureSkew / time.Second)
	if err != nil || strconv.FormatInt(stamp, 10) != timestamps[0] ||
		stamp < now.Unix()-window || stamp > now.Unix()+window {
		return false
	}
	got, err := hex.DecodeString(signatures[0])
	if err != nil {
		return false
	}
	hash := sha256.New()
	hash.Write([]byte(timestamps[0]))
	hash.Write([]byte(nonces[0]))
	hash.Write([]byte(a.encryptKey))
	hash.Write(raw)
	return subtle.ConstantTimeCompare(got, hash.Sum(nil)) == 1
}

func decryptFeishu(key, encoded string) ([]byte, error) {
	buf, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(buf) < 2*aes.BlockSize || len(buf)%aes.BlockSize != 0 {
		return nil, errUnverified
	}
	keyDigest := sha256.Sum256([]byte(key))
	block, err := aes.NewCipher(keyDigest[:])
	if err != nil {
		return nil, errUnverified
	}
	iv, data := buf[:aes.BlockSize], buf[aes.BlockSize:]
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(data, data)
	last := data[len(data)-1]
	pad := int(last)
	valid := subtle.ConstantTimeLessOrEq(1, pad) & subtle.ConstantTimeLessOrEq(pad, aes.BlockSize)
	for i := 1; i <= aes.BlockSize; i++ {
		matches := subtle.ConstantTimeByteEq(data[len(data)-i], last)
		valid &= 1 ^ (subtle.ConstantTimeLessOrEq(i, pad) & (1 ^ matches))
	}
	if valid != 1 {
		return nil, errUnverified
	}
	return data[:len(data)-pad], nil
}

func (a feishuAdapter) acceptsTenant(tenant string, direct bool) bool {
	if a.tenant != "" {
		return tenant == a.tenant
	}
	return ((direct && a.openPrivate) || (!direct && a.openChats)) && contract.ValidToken(tenant)
}

func (a feishuAdapter) normalize(e feishuEnvelope) (delivery, error) {
	if (e.Type != "" && e.Type != "event_callback") || e.Schema != "2.0" || e.Header.Type != feishuEvent ||
		!a.acceptsTenant(e.Header.Tenant, e.Event.Message.ChatType == "p2p") || e.Header.App != a.app {
		return delivery{}, nil
	}
	m, s := e.Event.Message, e.Event.Sender
	if s.Type != "user" || s.ID.OpenID == a.bot || (a.tenant != "" && s.Tenant != "" && s.Tenant != a.tenant) ||
		m.Type != "text" || (m.ChatType != "p2p" && m.ChatType != "group") {
		return delivery{}, nil
	}
	if !feishuID(s.ID.OpenID, "ou_") || !feishuID(m.Chat, "oc_") || !feishuID(m.ID, "om_") {
		return delivery{}, errEvent
	}
	var content struct {
		Text string `json:"text"`
	}
	if !decodeObject([]byte(m.Content), &content) {
		return delivery{}, errEvent
	}
	text := strings.TrimSpace(content.Text)
	mentioned := strings.HasPrefix(text, "@")
	if mentioned {
		key := mentionKey.FindString(text)
		if !a.botMention(key, m.Mentions, e.Header.Tenant) {
			return delivery{}, nil
		}
		text = strings.TrimSpace(text[len(key):])
	}
	in := message{provider: "feishu", tenant: e.Header.Tenant, app: a.app, id: m.ID, chat: m.Chat,
		sender: s.ID.OpenID, direct: m.ChatType == "p2p", source: content.Text}
	if a.messaging {
		if (m.Parent != "" && (!feishuID(m.Parent, "om_") || m.Parent == m.ID)) ||
			(m.Root != "" && (!feishuID(m.Root, "om_") || m.Root == m.ID)) {
			return delivery{}, errEvent
		}
		in.parent, in.root = m.Parent, m.Root
		word, rest := splitWord(text)
		switch {
		case text == "换个话题" && in.direct:
			in.kind = newTopicCommand
			return delivery{message: &in}, nil
		case word == "跟进" && (in.direct || mentioned || a.acceptGroupText || in.parent != "" || in.root != ""):
			in.kind = followupCommand
			if contract.ValidID(rest, "task") {
				in.target = rest
			}
			return delivery{message: &in}, nil
		}
		if a.isOperation != nil && a.isOperation(text) && validMaterial(text, maxInputBytes) && (in.direct || mentioned || a.acceptGroupText || in.parent != "" || in.root != "") {
			in.kind, in.material, in.chatFallback = ChatTurn, text, true
			return delivery{message: &in}, nil
		}
		if a.conversation && word != "状态" && word != "补充" && !strings.HasPrefix(text, "/") {
			topLevel := in.direct || mentioned || a.acceptGroupText
			if (topLevel || in.parent != "" || in.root != "") && validMaterial(text, maxInputBytes) {
				in.kind, in.material, in.chatFallback = ChatTurn, text, topLevel
				return delivery{message: &in}, nil
			}
			return delivery{}, nil
		}
		if in.parseControl(text) {
			return delivery{message: &in}, nil
		}
	}
	material, command := strings.CutPrefix(text, "/ato run ")
	allowPlain := (!in.direct && (mentioned || a.acceptGroupText)) || (in.direct && (a.openPrivate || a.groupUsers[in.sender] != nil))
	if !command && allowPlain && m.Parent == "" && m.Root == "" {
		word, _ := splitWord(text)
		if word != "状态" && word != "补充" && !strings.HasPrefix(text, "/") {
			in.plain = true
			material, command = text, true
		}
	}
	material = strings.TrimSpace(material)
	if !command || !validMaterial(material, maxTaskBytes) {
		return delivery{}, nil
	}
	in.material = material
	return delivery{message: &in}, nil
}

const (
	statusCommand  = "status"
	inputCommand   = "input"
	invalidCommand = "invalid"
	maxInputBytes  = 8192
)

func (m *message) parseControl(text string) bool {
	isReply := m.parent != "" || m.root != ""
	word, rest := splitWord(text)
	switch word {
	case "状态":
		if contract.ValidID(rest, "task") {
			m.kind, m.target = statusCommand, rest
			return true
		}
		if !isReply && rest != "" {
			return false
		}
		m.kind = statusCommand
		if rest != "" {
			m.kind = invalidCommand
		}
	case "补充":
		id, material := splitWord(rest)
		if contract.ValidID(id, "task") {
			m.target = id
			text = material
		} else if !isReply {
			return false
		} else if rest == "" || strings.HasPrefix(id, "task-") {
			m.kind = invalidCommand
			return true
		}
		m.setInput(text)
	default:
		if !isReply || text == "" {
			return false
		}
		if word == "/ato" {
			m.kind = invalidCommand
		} else {
			m.setInput(text)
		}
	}
	return true
}

func (m *message) setInput(text string) {
	m.kind = invalidCommand
	if validMaterial(text, maxInputBytes) {
		m.kind, m.material = inputCommand, text
	}
}

func splitWord(text string) (string, string) {
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		return text[:i], strings.TrimSpace(text[i:])
	}
	return text, ""
}

func validMaterial(text string, limit int) bool {
	return text != "" && len(text) <= limit &&
		strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) == -1
}

func (a feishuAdapter) botMention(key string, mentions []feishuMention, tenant string) bool {
	if key == "" || len(key) > len("@_user_999999") {
		return false
	}
	count := 0
	for _, mention := range mentions {
		if mention.Key != key {
			continue
		}
		if mention.ID.OpenID != a.bot || (mention.Tenant != "" && mention.Tenant != tenant) {
			return false
		}
		count++
	}
	return count == 1
}

var _ adapter = feishuAdapter{}
