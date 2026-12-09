package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"

	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	_ "modernc.org/sqlite"
)

//go:embed static
var web embed.FS

const prefix = "/ato/publish-trial/"
const origin = "https://app.aias.eu.org"
const version = "v2.6.0"
const handoffTTL = 24 * time.Hour

var channels = map[string]int{"x": 1, "douyin": 2, "red": 4, "wechat": 8}
var requestKey = regexp.MustCompile("^[a-fA-F0-9-]{32,40}$")

type trial struct {
	db      *sql.DB
	key     []byte
	assets  string
	edition string
}
type batch struct {
	ID        string
	Created   int64
	Selected  int
	Confirmed int
	Edition   string
	owner     string
}

func (t *trial) mac(value string) string {
	h := hmac.New(sha256.New, t.key)
	h.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func (t *trial) token(role string, expiry int64) string {
	n := strconv.FormatInt(expiry, 10)
	return n + "." + t.mac(role+"/"+n)
}
func (t *trial) valid(value, role string) bool {
	n, _, ok := strings.Cut(value, ".")
	expires, err := strconv.ParseInt(n, 10, 64)
	return ok && err == nil && expires > time.Now().Unix() && hmac.Equal([]byte(value), []byte(t.token(role, expires)))
}

const workspaceCookie = "ato_trial_workspace"

func (t *trial) owner(r *http.Request) string {
	c, err := r.Cookie(workspaceCookie)
	if err != nil || len(c.Value) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(c.Value); err != nil {
		return ""
	}
	return t.mac("workspace/" + c.Value)
}
func (t *trial) console(w http.ResponseWriter, r *http.Request) {
	if t.owner(r) == "" {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			http.Error(w, "工作区暂时无法打开", 500)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: workspaceCookie, Value: hex.EncodeToString(key),
			Path: prefix, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: 365 * 24 * 3600})
	}
	jsonOut(w, map[string]string{"edition": t.edition, "version": version})
}
func (t *trial) workspace(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner := t.owner(r)
		if owner == "" {
			http.Error(w, "请刷新试用台并允许本站存储 Cookie", 400)
			return
		}
		next(w, r, owner)
	}
}
func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		http.Error(w, "请求无效", 400)
		return false
	}
	return true
}
func (t *trial) list(w http.ResponseWriter, r *http.Request, owner string) {
	rows, err := t.db.Query("SELECT id,created,selected,confirmed,edition FROM batches WHERE owner=? ORDER BY rowid DESC LIMIT 30", owner)
	if err != nil {
		http.Error(w, "暂时无法读取批次", 500)
		return
	}
	defer rows.Close()
	all := []batch{}
	for rows.Next() {
		var b batch
		if err := rows.Scan(&b.ID, &b.Created, &b.Selected, &b.Confirmed, &b.Edition); err != nil {
			http.Error(w, "批次读取失败", 500)
			return
		}
		all = append(all, b)
	}
	if rows.Err() != nil {
		http.Error(w, "批次读取失败", 500)
		return
	}
	jsonOut(w, all)
}
func (t *trial) create(w http.ResponseWriter, r *http.Request, owner string) {
	var input struct {
		Request, Edition string
		Channels         []string
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !requestKey.MatchString(input.Request) || input.Edition != t.edition {
		http.Error(w, "请重新载入版本预览", 409)
		return
	}
	mask := 0
	for _, c := range input.Channels {
		bit, ok := channels[c]
		if !ok {
			http.Error(w, "未知渠道", 400)
			return
		}
		mask |= bit
	}
	if mask == 0 {
		http.Error(w, "请选择渠道", 400)
		return
	}
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		http.Error(w, "批次创建失败", 500)
		return
	}
	request := owner + "/" + input.Request
	_, err := t.db.Exec("INSERT INTO batches(id,request,created,selected,edition,owner) VALUES(?,?,?,?,?,?) ON CONFLICT(request) DO NOTHING", hex.EncodeToString(buf), request, time.Now().Unix(), mask, t.edition, owner)
	if err != nil {
		http.Error(w, "批次创建失败", 500)
		return
	}
	var b batch
	if err = t.db.QueryRow("SELECT id,created,selected,confirmed,edition FROM batches WHERE owner=? AND request=?", owner, request).Scan(&b.ID, &b.Created, &b.Selected, &b.Confirmed, &b.Edition); err != nil {
		http.Error(w, "批次读取失败", 500)
		return
	}
	if b.Selected != mask || b.Edition != input.Edition {
		http.Error(w, "同一请求已用于其他投递", 409)
		return
	}
	jsonOut(w, b)
}
func (t *trial) get(w http.ResponseWriter, r *http.Request) (batch, bool) {
	var b batch
	err := t.db.QueryRow("SELECT id,created,selected,confirmed,edition,owner FROM batches WHERE id=?", r.PathValue("id")).Scan(&b.ID, &b.Created, &b.Selected, &b.Confirmed, &b.Edition, &b.owner)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "找不到批次", 404)
		return b, false
	}
	if err != nil {
		http.Error(w, "批次读取失败", 500)
		return b, false
	}
	return b, true
}
func (t *trial) handoffToken(b batch) string {
	return t.token("handoff/"+b.ID, b.Created+int64(handoffTTL.Seconds()))
}
func (t *trial) relay(w http.ResponseWriter, r *http.Request, owner string) {
	b, ok := t.get(w, r)
	if !ok {
		return
	}
	if b.owner != owner {
		http.NotFound(w, r)
		return
	}
	if b.Selected&12 == 0 || b.Created+int64(handoffTTL.Seconds()) <= time.Now().Unix() {
		http.Error(w, "此批次没有有效接力", 410)
		return
	}
	link := origin + prefix + "#handoff=" + b.ID + "." + t.handoffToken(b)
	if r.PathValue("kind") == "qr" {
		png, err := qrcode.Encode(link, qrcode.Medium, 296)
		if err != nil {
			http.Error(w, "二维码生成失败", 500)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(png)
		return
	}
	if r.PathValue("kind") != "link" {
		http.NotFound(w, r)
		return
	}
	jsonOut(w, map[string]string{"url": link})
}
func (t *trial) phone(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !t.valid(key, "handoff/"+r.PathValue("id")) {
		http.Error(w, "接力链接已过期或无效", 403)
		return
	}
	b, ok := t.get(w, r)
	if !ok {
		return
	}
	if r.Method == "POST" {
		var input struct{ Channel string }
		if !readJSON(w, r, &input) {
			return
		}
		bit := channels[input.Channel]
		if bit&12 == 0 || b.Selected&bit == 0 {
			http.Error(w, "此渠道未参与接力", 400)
			return
		}
		if _, err := t.db.Exec("UPDATE batches SET confirmed=confirmed|? WHERE id=?", bit, b.ID); err != nil {
			http.Error(w, "保存失败", 500)
			return
		}
		b, ok = t.get(w, r)
		if !ok {
			return
		}
	}
	b.Selected &= 12
	b.Confirmed &= 12
	jsonOut(w, b)
}
func main() {
	credentials := os.Getenv("CREDENTIALS_DIRECTORY")
	key, err := os.ReadFile(filepath.Join(credentials, "trial-key"))
	if err != nil {
		log.Fatal(err)
	}
	t := trial{key: key, assets: "/opt/ato-publish-trial/editions"}
	if len(key) < 32 {
		log.Fatal("short credential")
	}
	manifest, err := os.ReadFile("/opt/ato-publish-trial/current-edition")
	if err != nil {
		log.Fatal(err)
	}
	t.edition = strings.TrimSpace(string(manifest))
	if !regexp.MustCompile("^[a-f0-9]{64}$").MatchString(t.edition) {
		log.Fatal("bad edition")
	}
	t.db, err = sql.Open("sqlite", filepath.Join(os.Getenv("STATE_DIRECTORY"), "batches.db"))
	if err != nil {
		log.Fatal(err)
	}
	t.db.SetMaxOpenConns(1)
	_, err = t.db.Exec("CREATE TABLE IF NOT EXISTS batches(id TEXT PRIMARY KEY,request TEXT NOT NULL UNIQUE,created INTEGER NOT NULL,selected INTEGER NOT NULL,confirmed INTEGER NOT NULL DEFAULT 0,edition TEXT NOT NULL)")
	if err != nil {
		log.Fatal(err)
	}
	// Register browser ownership without assigning any previous private batches to public visitors.
	tx, err := t.db.Begin()
	if err != nil {
		log.Fatal(err)
	}
	var schema int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&schema); err != nil {
		log.Fatal(err)
	}
	if schema == 0 {
		_, err = tx.Exec("ALTER TABLE batches ADD COLUMN owner TEXT NOT NULL DEFAULT ''; CREATE INDEX batches_by_owner ON batches(owner); PRAGMA user_version=1")
		if err != nil {
			tx.Rollback()
			log.Fatal(err)
		}
	} else if schema != 1 {
		tx.Rollback()
		log.Fatal("unknown trial database version")
	}
	if err = tx.Commit(); err != nil {
		log.Fatal(err)
	}
	m := http.NewServeMux()
	m.HandleFunc("GET /api/console", t.console)
	m.HandleFunc("GET /api/batches", t.workspace(t.list))
	m.HandleFunc("POST /api/batches", t.workspace(t.create))
	m.HandleFunc("GET /api/batches/{id}/relay/{kind}", t.workspace(t.relay))
	m.HandleFunc("GET /api/phone/{id}", t.phone)
	m.HandleFunc("POST /api/phone/{id}", t.phone)
	m.HandleFunc("GET /editions/{edition}/{file}", func(w http.ResponseWriter, r *http.Request) {
		edition, name := r.PathValue("edition"), r.PathValue("file")
		if len(edition) != 64 || strings.Trim(edition, "0123456789abcdef") != "" {
			http.NotFound(w, r)
			return
		}
		switch name {
		case "cover.png", "article.png", "release.mp4", "release.json":
			http.ServeFile(w, r, filepath.Join(t.assets, edition, name))
		default:
			http.NotFound(w, r)
		}
	})
	static, _ := fs.Sub(web, "static")
	m.Handle("GET /", http.FileServer(http.FS(static)))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; media-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Method == "POST" && r.Header.Get("Origin") != origin {
			http.Error(w, "无效来源", 403)
			return
		}
		m.ServeHTTP(w, r)
	})
	address := os.Getenv("ATO_PUBLISH_TRIAL_ADDR")
	if address == "" {
		address = "127.0.0.1:19886"
	}
	s := http.Server{Addr: address, Handler: h, ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(s.ListenAndServe())
}
