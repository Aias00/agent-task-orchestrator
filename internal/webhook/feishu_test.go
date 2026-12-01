package webhook

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	fixtureKey   = "fixture-encrypt-key"
	fixtureToken = "fixture-verification"
	// Independent OpenSSL vector for the Feishu encrypt wrapper, with IV 00..0f.
	challengeBody = `{"encrypt":"AAECAwQFBgcICQoLDA0OD8X40qlRsQghkDJ2vsQAUKntNgIEwZwO2VYaFjC7+Sbf2bU83wpI4fqD2oE7xUG0FnEM6fN3j1jF/jx6WXMkKI4waxtQV/kVG9tJRIQ9Nw4RGJbqOpSqJ7Y5zKJPjuXMQA=="}`
)

// Events API 2.0 uses a JSON string in message.content and mention key references
// in the text. These are synthetic IDs using the published receive-event shape.
const messageShape = `{
  "schema": "2.0",
  "header": {
    "event_id": "%s", "event_type": "im.message.receive_v1",
    "create_time": "1760000000000", "token": "", "app_id": "cli_example", "tenant_key": "tenant_example"
  },
  "event": {
    "sender": {"sender_id": {"union_id": "on_example", "open_id": "ou_sender"},
               "sender_type": "user", "tenant_key": "tenant_example"},
    "message": {"message_id": "om_example", "chat_id": "oc_example", "chat_type": "group",
                "message_type": "text", "content": %s%s}
  }
}`

func fixtureFeishu() feishuAdapter {
	return newFeishu("tenant_example", "cli_example", "ou_bot", fixtureKey, fixtureToken)
}

func fixtureEvent(t *testing.T, eventID, text string) string {
	t.Helper()
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(string(content))
	if err != nil {
		t.Fatal(err)
	}
	mentions := ""
	if strings.HasPrefix(text, "@_user_1 ") {
		mentions = `,"mentions":[{"key":"@_user_1","id":{"open_id":"ou_bot"},"name":"ATO","tenant_key":"tenant_example"}]`
	}
	return fmt.Sprintf(messageShape, eventID, encoded, mentions)
}

func encryptFixture(t *testing.T, plain string) []byte {
	t.Helper()
	key := sha256.Sum256([]byte(fixtureKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{7}, aes.BlockSize)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(padded, padded)
	return []byte(`{"encrypt":"` + base64.StdEncoding.EncodeToString(append(iv, padded...)) + `"}`)
}

func signFixture(raw []byte, at time.Time) http.Header {
	timestamp := fmt.Sprint(at.Unix())
	sum := sha256.Sum256([]byte(timestamp + "fixture-nonce" + fixtureKey + string(raw)))
	h := http.Header{}
	h.Set("X-Lark-Request-Timestamp", timestamp)
	h.Set("X-Lark-Request-Nonce", "fixture-nonce")
	h.Set("X-Lark-Signature", hex.EncodeToString(sum[:]))
	return h
}

func TestFeishuChallengeAndRawSignature(t *testing.T) {
	now := time.Unix(1760000000, 0)
	a := fixtureFeishu()
	raw := []byte(challengeBody)
	headers := signFixture(raw, now)
	if got := headers.Get("X-Lark-Signature"); got != "f19cb498083e108992866b4bf8e04682e31a653f759f44646a080ef47846782c" {
		t.Fatal("challenge fixture differs from the independent signature")
	}
	for _, h := range []http.Header{nil, headers} {
		result, err := a.decode(h, raw, now)
		if err != nil || result.challenge["challenge"] != `demo"value` || result.message != nil {
			t.Fatalf("challenge was not verified: %v", err)
		}
	}
	for name, body := range map[string][]byte{
		"altered raw bytes":   append(bytes.Clone(raw), ' '),
		"plaintext downgrade": []byte(`{"type":"url_verification","challenge":"demo","token":"fixture-verification"}`),
		"missing token match": encryptFixture(t, `{"type":"url_verification","challenge":"demo","token":"wrong"}`),
	} {
		t.Run(name, func(t *testing.T) {
			h := headers
			if name != "altered raw bytes" {
				h = signFixture(body, now)
			}
			if _, err := a.decode(h, body, now); err != errUnverified {
				t.Fatalf("wanted rejected callback, got %v", err)
			}
		})
	}

	// Flip the last byte of the penultimate ciphertext block so a padding
	// octet changes deterministically, then sign the altered wrapper.
	var wrapped struct{ Encrypt string }
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		t.Fatal(err)
	}
	malformed, err := base64.StdEncoding.DecodeString(wrapped.Encrypt)
	if err != nil {
		t.Fatal(err)
	}
	malformed[len(malformed)-aes.BlockSize-1] ^= 1
	badEncoding := base64.StdEncoding.EncodeToString(malformed)
	if _, err := decryptFeishu(fixtureKey, badEncoding); err != errUnverified {
		t.Fatalf("decryption did not reject invalid PKCS7: %v", err)
	}
	badPad := []byte(`{"encrypt":"` + badEncoding + `"}`)
	if _, err := a.decode(signFixture(badPad, now), badPad, now); err != errUnverified {
		t.Fatalf("invalid PKCS7 accepted: %v", err)
	}
}

func TestFeishuMessagePolicy(t *testing.T) {
	now := time.Unix(1760000000, 0)
	a := fixtureFeishu()
	want := "整理预算说明"
	plain := fixtureEvent(t, "first", "@_user_1 /ato run "+want)
	raw := encryptFixture(t, plain)
	result, err := a.decode(signFixture(raw, now), raw, now)
	if err != nil || result.message == nil || result.message.id != "om_example" || result.message.material != want {
		t.Fatalf("event did not normalize: %+v, %v", result, err)
	}
	for _, h := range []http.Header{nil, signFixture(raw, now.Add(-signatureSkew-time.Second)), signFixture(raw, now.Add(signatureSkew+time.Second))} {
		if _, err := a.decode(h, raw, now); err != errUnverified {
			t.Fatalf("accepted unsigned or stale event: %v", err)
		}
	}
	duplicateHeader := signFixture(raw, now)
	duplicateHeader.Add("X-Lark-Request-Nonce", duplicateHeader.Get("X-Lark-Request-Nonce"))
	if _, err := a.decode(duplicateHeader, raw, now); err != errUnverified {
		t.Fatalf("accepted repeated nonce header: %v", err)
	}

	p2p := strings.Replace(plain, `"group"`, `"p2p"`, 1)
	p2p = strings.Replace(p2p, "@_user_1 /ato", "/ato", 1)
	direct := encryptFixture(t, p2p)
	result, err = a.decode(signFixture(direct, now), direct, now)
	if err != nil || result.message == nil || result.message.material != want {
		t.Fatalf("direct command did not normalize: %+v, %v", result, err)
	}
	for name, unwanted := range map[string]string{
		"foreign app":                strings.Replace(plain, "cli_example", "cli_foreign", 1),
		"foreign tenant":             strings.Replace(plain, "tenant_example", "foreign_tenant", 1),
		"bot sender":                 strings.Replace(plain, `"sender_type": "user"`, `"sender_type": "bot"`, 1),
		"unverified natural mention": fixtureEvent(t, "first", "@ATO "+want),
		"other natural mention":      strings.Replace(fixtureEvent(t, "first", "@_user_1 "+want), "ou_bot", "ou_other", 1),
		"other mention":              strings.Replace(plain, "ou_bot", "ou_other", 1),
		"ordinary conversation":      fixtureEvent(t, "first", "tell me how to /ato run "+want),
		"oversized material":         fixtureEvent(t, "first", "@_user_1 /ato run "+strings.Repeat("x", maxTaskBytes+1)),
	} {
		t.Run(name, func(t *testing.T) {
			raw := encryptFixture(t, unwanted)
			result, err := a.decode(signFixture(raw, now), raw, now)
			if err != nil || result.message != nil || result.challenge != nil {
				t.Fatalf("expected ignored event: %+v, %v", result, err)
			}
		})
	}
}
