package webhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	telegramPath         = "/webhooks/telegram"
	telegramAPI          = "https://api.telegram.org"
	telegramSecretHeader = "X-Telegram-Bot-Api-Secret-Token"
)

var telegramSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
var telegramToken = regexp.MustCompile(`^([1-9][0-9]{0,15}):[A-Za-z0-9_-]{20,128}$`)
var telegramUsername = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{4,31}$`)

type telegramConfig struct {
	TokenEnv         string                         `json:"bot_token_env"`
	WebhookSecretEnv string                         `json:"webhook_secret_env"`
	Username         string                         `json:"bot_username,omitempty"`
	Routes           map[string]telegramRouteConfig `json:"routes"`
}

type telegramRouteConfig struct {
	SenderIDs []string        `json:"sender_user_ids"`
	TaskIDs   []string        `json:"task_ids,omitempty"`
	Repo      string          `json:"repo"`
	Node      string          `json:"node,omitempty"`
	Spec      json.RawMessage `json:"spec"`
}

type telegramSettings struct {
	telegramAdapter
	token  string
	routes map[string]route
}

func telegramID(value string, signed bool) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && validTelegramID(id, signed) && strconv.FormatInt(id, 10) == value
}

func validTelegramID(id int64, signed bool) bool {
	return id < 1<<52 && (id > 0 || signed && id < 0 && id > -(1<<52))
}

func compileTelegram(cfg telegramConfig) (*telegramSettings, error) {
	token, err := secret(cfg.TokenEnv, "bot_token_env")
	match := telegramToken.FindStringSubmatch(token)
	if err != nil || match == nil || !telegramID(match[1], false) {
		return nil, errors.New("bot_token_env must name a Telegram bot token")
	}
	verify, err := secret(cfg.WebhookSecretEnv, "webhook_secret_env")
	if err != nil || !telegramSecret.MatchString(verify) || verify == token {
		return nil, errors.New("webhook_secret_env must name a Telegram webhook secret")
	}
	if cfg.Username != "" && !telegramUsername.MatchString(cfg.Username) {
		return nil, errors.New("invalid Telegram bot_username")
	}
	if len(cfg.Routes) == 0 || len(cfg.Routes) > 64 {
		return nil, errors.New("configure between 1 and 64 Telegram chat routes")
	}
	out := &telegramSettings{
		telegramAdapter: telegramAdapter{bot: match[1], username: cfg.Username, digest: sha256.Sum256([]byte(verify))},
		token:           token, routes: make(map[string]route, len(cfg.Routes)),
	}
	for chat, item := range cfg.Routes {
		if !telegramID(chat, true) {
			return nil, errors.New("invalid Telegram chat route ID")
		}
		r, err := compileChannelRoute(routeConfig{SenderOpenIDs: item.SenderIDs, TaskIDs: item.TaskIDs, Repo: item.Repo, Node: item.Node, Spec: item.Spec},
			func(id string) bool { return telegramID(id, false) && id != out.bot }, false)
		if err != nil {
			return nil, err
		}
		out.routes[chat] = r
	}
	return out, nil
}

type telegramAdapter struct {
	bot, username string
	digest        [sha256.Size]byte
}

func (a telegramAdapter) decode(headers http.Header, raw []byte, _ time.Time) (delivery, error) {
	values := headers.Values(telegramSecretHeader)
	if len(values) != 1 {
		return delivery{}, errUnverified
	}
	digest := sha256.Sum256([]byte(values[0]))
	if subtle.ConstantTimeCompare(digest[:], a.digest[:]) != 1 {
		return delivery{}, errUnverified
	}
	var update struct {
		ID      *int64 `json:"update_id"`
		Message *struct {
			ID         int64           `json:"message_id"`
			Text       string          `json:"text"`
			Topic      bool            `json:"is_topic_message"`
			SenderChat json.RawMessage `json:"sender_chat"`
			From       *struct {
				ID  int64 `json:"id"`
				Bot bool  `json:"is_bot"`
			} `json:"from"`
			Chat struct {
				ID   int64  `json:"id"`
				Type string `json:"type"`
			} `json:"chat"`
			Reply *struct {
				ID   int64 `json:"message_id"`
				Chat struct {
					ID int64 `json:"id"`
				} `json:"chat"`
			} `json:"reply_to_message"`
		} `json:"message"`
	}
	if !decodeObject(raw, &update) || update.ID == nil || *update.ID < 0 {
		return delivery{}, errEvent
	}
	m := update.Message
	if m == nil || m.From == nil || m.From.Bot || len(m.SenderChat) != 0 || m.Topic ||
		(m.Chat.Type != "private" && m.Chat.Type != "group" && m.Chat.Type != "supergroup") {
		return delivery{}, nil
	}
	if !validTelegramID(m.ID, false) || !validTelegramID(m.Chat.ID, true) || !validTelegramID(m.From.ID, false) {
		return delivery{}, errEvent
	}
	if strconv.FormatInt(m.From.ID, 10) == a.bot {
		return delivery{}, nil
	}
	in := message{provider: "telegram", app: a.bot, id: strconv.FormatInt(m.ID, 10),
		chat: strconv.FormatInt(m.Chat.ID, 10), sender: strconv.FormatInt(m.From.ID, 10), direct: m.Chat.Type == "private"}
	if m.Reply != nil {
		if !validTelegramID(m.Reply.ID, false) || m.Reply.ID >= m.ID || m.Reply.Chat.ID != m.Chat.ID {
			return delivery{}, errEvent
		}
		in.parent = strconv.FormatInt(m.Reply.ID, 10)
	}
	text := strings.TrimSpace(m.Text)
	word, rest := splitWord(text)
	if _, addressed := strings.CutPrefix(word, "/ato@"); addressed {
		if a.username == "" || !strings.EqualFold(word, "/ato@"+a.username) {
			return delivery{}, nil
		}
		text = "/ato " + rest
	}
	if material, ok := strings.CutPrefix(text, "/ato run "); ok {
		if material = strings.TrimSpace(material); validMaterial(material, maxTaskBytes) {
			in.material = material
			return delivery{message: &in}, nil
		}
		return delivery{}, nil
	}
	if command, ok := strings.CutPrefix(text, "/ato "); ok {
		name, args := splitWord(command)
		switch name {
		case "status":
			text = strings.TrimSpace("状态 " + args)
		case "input":
			text = strings.TrimSpace("补充 " + args)
		}
	}
	if in.parseControl(text) {
		return delivery{message: &in}, nil
	}
	return delivery{}, nil
}

type telegramReplies struct {
	bot, token string
	client     *http.Client
}

func (t telegramReplies) send(ctx context.Context, r replyIntent) (string, string) {
	if r.app != t.bot || !telegramID(r.chat, true) || !telegramID(r.id, false) {
		return "", "unavailable"
	}
	chat, _ := strconv.ParseInt(r.chat, 10, 64)
	messageID, _ := strconv.ParseInt(r.id, 10, 64)
	raw, _ := json.Marshal(map[string]any{
		"chat_id": chat, "text": r.text,
		"reply_parameters":     map[string]any{"message_id": messageID, "allow_sending_without_reply": false},
		"link_preview_options": map[string]bool{"is_disabled": true},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, telegramAPI+"/bot"+t.token+"/sendMessage", bytes.NewReader(raw))
	if err != nil {
		return "", "unavailable"
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", uncertain
	}
	defer resp.Body.Close()
	var result struct {
		OK     bool `json:"ok"`
		Result struct {
			ID   int64 `json:"message_id"`
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"result"`
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	if resp.StatusCode != http.StatusOK || err != nil || len(raw) > maxReceiptBytes ||
		!decodeObject(raw, &result) || !result.OK || !validTelegramID(result.Result.ID, false) ||
		result.Result.ID <= messageID || result.Result.Chat.ID != chat {
		return "", uncertain
	}
	return strconv.FormatInt(result.Result.ID, 10), "sent"
}

var _ adapter = telegramAdapter{}
