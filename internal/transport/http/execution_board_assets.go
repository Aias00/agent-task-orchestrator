package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
)

const executionBoardManifest = ".vite/manifest.json"

type viteChunk struct {
	File           string   `json:"file"`
	IsEntry        bool     `json:"isEntry"`
	Imports        []string `json:"imports"`
	DynamicImports []string `json:"dynamicImports"`
	CSS            []string `json:"css"`
	Assets         []string `json:"assets"`
}

// ExecutionBoardAssets holds one Vite release rooted at dist.
type ExecutionBoardAssets struct {
	files   fs.FS
	public  map[string]bool
	entry   string
	preload []string
	css     []string
}

var boardAssetPath = regexp.MustCompile(`^assets/(?:[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)
var boardAssetHash = regexp.MustCompile(`-[a-zA-Z0-9_-]{8,}\.[a-zA-Z0-9]+$`)

// LoadExecutionBoardAssets accepts Vite's default manifest and HTML entry key.
// The server supplies the HTML shell. Only manifest-listed release files are served.
func LoadExecutionBoardAssets(files fs.FS) (*ExecutionBoardAssets, error) {
	raw, err := fs.ReadFile(files, executionBoardManifest)
	if err != nil {
		return nil, err
	}
	var chunks map[string]viteChunk
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return nil, fmt.Errorf("execution board manifest: %w", err)
	}
	entry, ok := chunks["index.html"]
	if !ok || !entry.IsEntry || !strings.HasSuffix(entry.File, ".js") {
		return nil, errors.New("execution board manifest has no index.html JavaScript entry")
	}
	board := &ExecutionBoardAssets{files: files, entry: entry.File, public: make(map[string]bool)}
	for _, chunk := range chunks {
		paths := slices.Concat([]string{chunk.File}, chunk.CSS, chunk.Assets)
		for _, file := range paths {
			if !boardAssetPath.MatchString(file) {
				return nil, fmt.Errorf("invalid execution board asset %q", file)
			}
			info, err := fs.Stat(files, file)
			if err != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("execution board asset %q is unavailable", file)
			}
			board.public[file] = true
		}
		for _, dependency := range slices.Concat(chunk.Imports, chunk.DynamicImports) {
			if _, ok := chunks[dependency]; !ok {
				return nil, fmt.Errorf("missing execution board dependency %q", dependency)
			}
		}
	}
	seen := make(map[string]bool)
	var collect func(string)
	collect = func(key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		chunk := chunks[key]
		for _, dependency := range chunk.Imports {
			collect(dependency)
		}
		if key != "index.html" && !slices.Contains(board.preload, chunk.File) {
			board.preload = append(board.preload, chunk.File)
		}
		for _, file := range chunk.CSS {
			if !slices.Contains(board.css, file) {
				board.css = append(board.css, file)
			}
		}
	}
	collect("index.html")
	// Vite can publish the single CSS bundle as its own manifest chunk when
	// cssCodeSplit is disabled.
	for _, file := range slices.Sorted(maps.Keys(board.public)) {
		if strings.HasSuffix(file, ".css") && !slices.Contains(board.css, file) {
			board.css = append(board.css, file)
		}
	}
	return board, nil
}

func (a *ExecutionBoardAssets) serve(w http.ResponseWriter, r *http.Request, file string) {
	if a == nil || !a.public[file] {
		http.NotFound(w, r)
		return
	}
	f, err := a.files.Open(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	content, seekable := f.(io.ReadSeeker)
	if err != nil || !info.Mode().IsRegular() || !seekable {
		http.NotFound(w, r)
		return
	}
	if boardAssetHash.MatchString(path.Base(file)) {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	// Serve through Read and Seek so sandboxed hosts do not need the
	// platform's file-to-socket sendfile operation.
	http.ServeContent(w, r, file, info.ModTime(), struct{ io.ReadSeeker }{content})
}

var boardPage = template.Must(template.New("execution-board").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>ATO 执行工作台</title>
{{if .Entry}}
<meta name="ato-board-base" content="{{.Mount}}"><meta name="ato-api-base" content="{{.API}}">
<meta name="ato-board-session" content="{{.Session}}">
<meta name="ato-board-actions" content="{{.Actions}}">
<meta name="ato-board-control" content="{{.Control}}"><meta name="ato-board-answer" content="{{.Answer}}">
<meta name="ato-board-read-views" content="{{.ReadViews}}"><meta name="ato-board-save-views" content="{{.SaveViews}}">
<meta name="ato-board-submit" content="{{.Submit}}"><meta name="ato-board-cluster" content="{{.Cluster}}">
<meta name="ato-board-validate" content="{{.Validate}}">
{{range .Preload}}<link rel="modulepreload" href="{{$.Mount}}{{.}}">{{end}}
{{range .CSS}}<link rel="stylesheet" href="{{$.Mount}}{{.}}">{{end}}
<script type="module" src="{{.Mount}}{{.Entry}}"></script>
{{else}}<style>
:root{color-scheme:light dark;--bg:#f8f8f9;--card:#fff;--fg:#18181b;--muted:#71717a;--border:#e4e4e7;--primary:#18181b;--primary-fg:#fafafa;--danger-bg:#fef2f2;--danger-fg:#b91c1c;--danger-border:#fecaca}
@media(prefers-color-scheme:dark){:root{--bg:#09090b;--card:#101011;--fg:#fafafa;--muted:#a1a1aa;--border:#27272a;--primary:#fafafa;--primary-fg:#18181b;--danger-bg:#2a1215;--danger-fg:#fca5a5;--danger-border:#7f1d1d}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;padding:1.5rem;background:var(--bg);color:var(--fg);font:14px/1.5 system-ui,-apple-system,sans-serif}
main{width:100%;max-width:24rem;padding:1.75rem;border:1px solid var(--border);border-radius:0.75rem;background:var(--card)}
h1{margin:0 0 .35rem;font-size:1.125rem;font-weight:600;letter-spacing:-0.01em}
.sub{margin:0 0 1.25rem;font-size:.8125rem;color:var(--muted)}
.alert{margin:0 0 1rem;padding:.625rem .75rem;border:1px solid var(--danger-border);border-radius:.5rem;background:var(--danger-bg);color:var(--danger-fg);font-size:.8125rem}
form{display:grid;gap:1rem}
label{display:grid;gap:.375rem;font-size:.8125rem;font-weight:500}
input[type=password]{width:100%;height:2.25rem;padding:0 .75rem;border:1px solid var(--border);border-radius:.5rem;background:var(--bg);color:var(--fg);font:inherit}
input[type=password]:focus{outline:2px solid var(--fg);outline-offset:1px}
button{height:2.25rem;padding:0 1rem;border:0;border-radius:.5rem;background:var(--primary);color:var(--primary-fg);font:inherit;font-weight:500;cursor:pointer}
button:hover{opacity:.92}
</style>{{end}}</head>
<body>{{if .Entry}}<div id="root"></div>{{else}}
<main><h1>ATO 执行工作台</h1><p class="sub">使用个人凭据登录以查看或操作授权任务。</p>
{{if .Message}}<p class="alert" role="alert">{{.Message}}</p>{{end}}
<form method="post"><input type="hidden" name="action" value="login">
<label>个人凭据 <input name="credential" type="password" autocomplete="current-password" required></label>
<button type="submit">登录</button></form></main>
{{end}}</body></html>`))
