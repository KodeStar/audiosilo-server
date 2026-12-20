// Package web serves the browser UI baked into the server: the small,
// dependency-free connect and setup pages, the admin console at /admin (package
// adminui), and optionally the web player at /web.
//
// The connect/setup pages are plain HTML/CSS/JS (no build step) embedded in the
// binary; like the console they talk to the JSON API and are static, so the real
// authorization always happens at the API. The web player is a separate project
// (the audiosilo-frontend Expo export) and is NOT vendored here: it is served at
// runtime from a directory (config web_dir / AUDIOSILO_WEB_DIR) that the Docker
// image bakes in. When web_dir is unset or empty, /web is simply not mounted.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/kodestar/audiosilo-server/internal/web/adminui"
	"github.com/kodestar/audiosilo-server/internal/web/spa"
)

//go:embed assets
var assetsFS embed.FS

// contentSecurityPolicy locks the admin console and connect/setup pages down to
// same-origin resources.
// data: is allowed for images so the QR pairing PNG (a data URI) renders.
// manifest-src and worker-src ('self') let the admin console install as a PWA:
// fetch its web manifest and register its same-origin service worker (/sw.js).
// style-src-attr admits one style attribute by its hash and nothing else:
// WebKit (Safari) gives the button slot of every native <select>'s own
// user-agent shadow tree style="text-overflow:inherit" before it joins that
// tree, so the page's CSP is applied to it, and without the hash each page with
// a native <select> (the connect page's language picker, the console's
// NativeSelect) logs a refusal (#467). The attribute only hands the select's
// text-overflow to its button text and no select here sets one, so it renders
// the same either way; the hash only quiets the console. Any other style
// attribute is still refused, 'unsafe-hashes' sits on no script directive (so
// no event handler or javascript: URL is admitted), and a browser without
// style-src-attr falls back to style-src 'self'.
// It is a WebKit regression, fixed upstream by styling the slot from the UA
// style sheet (bugs.webkit.org 327212, 324283@main): drop the directive once
// the Safari releases without that fix are out of use.
const contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; " +
	"style-src 'self'; style-src-attr 'unsafe-hashes' " + webkitSelectStyleHash + "; " +
	"script-src 'self'; connect-src 'self'; " +
	"manifest-src 'self'; worker-src 'self'; base-uri 'none'; frame-ancestors 'none'"

// webkitSelectStyleHash is the CSP source for the exact attribute value
// "text-overflow:inherit" (TestCSPWebKitSelectStyleHash pins it).
const webkitSelectStyleHash = "'sha256-3oFxofzq3N//6J8H86e9ul4WT2OkJrtonB66gn/TLJw='"

// ContentSecurityPolicy is the strict same-origin CSP applied to the admin console
// and the baked-in connect pages. Exported so the api package can apply the identical policy
// to the first-run setup page it serves (the setup flow lives in api because it
// creates the admin account).
const ContentSecurityPolicy = contentSecurityPolicy

// Asset returns an embedded UI asset by name (e.g. "setup.html"). Used by the api
// package to serve the first-run setup page; callers set the content type + CSP.
func Asset(name string) ([]byte, error) {
	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		return nil, err
	}
	return fs.ReadFile(sub, name)
}

// Register mounts the web UI on mux:
//
//	GET /                 connect page (public)
//	GET /connect[/]       connect page (the copy-invite link target)
//	GET /admin[/...]      admin console (package adminui; the API enforces the admin role)
//	GET /assets/...       static CSS/JS of the connect and setup pages
//	GET /web/...          web player, served from webDir (only if non-empty)
//	GET /web/reader.html  the player's reader document, under its own policy (readerCSP)
//
// API routes registered on the same mux take precedence because ServeMux prefers
// more specific patterns.
func Register(mux *http.ServeMux, webDir string) error {
	static := staticMux{mux}
	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		return err
	}
	// One cache of ETags and gzip forms for every embedded page and asset below.
	files := spa.NewFiles()
	static.Handle("GET /assets/", noSniff(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files.ServeFS(w, r, sub, strings.TrimPrefix(r.URL.Path, "/assets/"))
	})))
	// Browsers request /favicon.ico at the site root by default; point it at the
	// embedded SVG mark (the HTML pages also link it explicitly via <link rel=icon>).
	static.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/assets/favicon.svg", http.StatusMovedPermanently)
	})
	// The admin console's PWA service worker and web manifest are served from the
	// site root: a service worker can only control pages at or below its own URL,
	// so /sw.js (scope "/") is what lets it control /admin.
	static.HandleFunc("GET /sw.js", rootAsset(files, sub, "sw.js", true))
	static.HandleFunc("GET /manifest.webmanifest", rootAsset(files, sub, "manifest.webmanifest", false))
	admin := adminui.Handler(adminui.FS(), contentSecurityPolicy)
	static.Handle("GET /admin", admin)
	static.Handle("GET /admin/", admin)
	connect := page(files, sub, "index.html")
	static.HandleFunc("GET /connect", connect)
	static.HandleFunc("GET /connect/", connect)
	// The catch-all is a static file only at "/": the 404s it answers elsewhere are
	// counted like any other request.
	mux.Handle("GET /", staticHandler{onlyRoot: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// "/" is the catch-all; only the exact root serves the connect page.
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		connect(w, r)
	})})

	if fsys, ok := playerFS(webDir); ok && spa.IsFile(fsys, "index.html") {
		player := spa.Handler(spa.Config{
			FS:          fsys,
			Prefix:      "/web",
			AssetDirs:   []string{"_expo", "assets"},
			DocumentCSP: htmlCSP,
		})
		reader := readerDocument(fsys)
		static.Handle("GET /web/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if IsReaderPath(r.URL.Path) {
				reader.ServeHTTP(w, r)
				return
			}
			player.ServeHTTP(w, r)
		}))
	}
	return nil
}

// readerFile is the player's reader document (Bridge Phase 3b), which the web
// player's reader screen frames: foliate-js and the reader in one inline script,
// no subresources (the frontend's public/reader.html, exported beside the app).
const readerFile = "reader.html"

// IsReaderPath reports whether a request's path names the reader document: the
// paths under /web/ the player's handler would answer with it (spa's "<p>.html";
// any case, as a case-insensitive disk opens any), so the reader is never served
// under the player's policy. Its route is GET /web/reader.html. The start gate
// asks it too (server.startingCSP): the one path whose answer may be framed.
func IsReaderPath(p string) bool {
	rel, ok := strings.CutPrefix(p, "/web/")
	if !ok {
		return false
	}
	rel = strings.Trim(rel, "/")
	return strings.EqualFold(rel, readerFile) || strings.EqualFold(rel, strings.TrimSuffix(readerFile, ".html"))
}

// readerDocument serves the reader document from the player's files (404 when
// the export has none: an older web build) under its own policy (readerCSP)
// instead of the player's. It is framed only by the player's own pages, so it
// replaces the site-wide X-Frame-Options DENY with SAMEORIGIN (frame-ancestors
// 'self' in the policy says the same to browsers that read it). Revalidated on
// each request (no-cache), like the player's documents.
func readerDocument(fsys fs.FS) http.Handler {
	files := spa.NewFiles()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		files.ServeDocument(w, r, fsys, readerFile, readerCSP)
	})
}

// readerCSP is the reader document's Content-Security-Policy (READ-ALONG-RESEARCH
// "Reader recipe"), inherited by the EPUB's blob: section frames: scripts only by
// the sha256 of the document's own inline scripts (inlineScriptHashes; none
// means none run), styles inline and from blob:, images and fonts from blob: and
// data:, frames only blob: (foliate's sections), no media, no requests at all
// (connect-src 'none': the host posts the book's bytes), no plugins, base or
// forms, and framed only by this origin (the player).
func readerCSP(html []byte) string {
	scriptSrc := "'none'"
	if hashes := inlineScriptHashes(html); len(hashes) > 0 {
		scriptSrc = strings.Join(hashes, " ")
	}
	return strings.Join([]string{
		"default-src 'none'",
		"script-src " + scriptSrc,
		"style-src 'unsafe-inline' blob:",
		"img-src blob: data:",
		"font-src blob: data:",
		"frame-src blob:",
		"media-src 'none'",
		"connect-src 'none'",
		"object-src 'none'",
		"base-uri 'none'",
		"form-action 'none'",
		"frame-ancestors 'self'",
	}, "; ")
}

// playerFS chooses where to serve the web player from: a player embedded in the
// binary (release builds, -tags embedplayer) takes precedence; otherwise web_dir
// on disk (env AUDIOSILO_WEB_DIR / config web_dir). Returns (nil, false) when
// neither is available.
func playerFS(webDir string) (fs.FS, bool) {
	if fsys, ok := embeddedPlayer(); ok {
		return fsys, true
	}
	if webDir != "" {
		return os.DirFS(webDir), true
	}
	return nil, false
}

// HasPlayer reports whether a usable web-player build (an index.html) is
// available - embedded or under webDir. Used to gate the web_player capability
// flag and to mount /web.
func HasPlayer(webDir string) bool {
	fsys, ok := playerFS(webDir)
	return ok && spa.IsFile(fsys, "index.html")
}

// PlayerSource says where the web player comes from: "embedded" (baked into
// this build), "dir" (served from webDir), or "" (none, so /web isn't mounted).
func PlayerSource(webDir string) string {
	if !HasPlayer(webDir) {
		return ""
	}
	if _, ok := embeddedPlayer(); ok {
		return "embedded"
	}
	return "dir"
}

// rootAsset serves one embedded asset from the site root (not under /assets/),
// with the strict same-origin CSP. Used for the PWA service worker and web
// manifest, which must live at the root for the worker's scope to cover /admin.
// noCache disables HTTP caching (so an updated worker is picked up promptly).
func rootAsset(files *spa.Files, fsys fs.FS, name string, noCache bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", spa.ContentType(name))
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if noCache {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeFS(w, r, fsys, name)
	}
}

// page returns a handler that serves a single HTML file with a strict CSP.
func page(files *spa.Files, fsys fs.FS, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		files.ServeFS(w, r, fsys, name)
	}
}

// noSniff wraps the static /assets/ file server with the site-wide CSP and the
// X-Content-Type-Options: nosniff header, so the served CSS/JS get MIME-sniffing
// protection consistent with the player assets.
func noSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

var inlineScriptRE = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)

// castSenderScripts are the Google Cast Web Sender's scripts, which the web
// player loads on Chromium to cast (capability cast): cast_sender.js (the
// player adds ?loadCastFramework=1, which a source's path ignores), the Cast
// framework it loads, and the Chrome sender API it loads from eureka/clank
// (<chrome version>/cast_sender.js, else the unversioned one). They are the only
// scripts from anywhere but the player's own origin, and they are paths, never
// the whole origin: www.gstatic.com serves many other scripts, AngularJS among
// them, a known CSP allowlist bypass that would let an HTML injection run script.
var castSenderScripts = []string{
	"https://www.gstatic.com/cv/js/sender/v1/cast_sender.js",
	"https://www.gstatic.com/cast/sdk/libs/sender/1.0/cast_framework.js",
	"https://www.gstatic.com/eureka/clank/",
}

// htmlCSP builds the player's Content-Security-Policy for one HTML document.
// Scripts stay strict ('self', the Cast Web Sender's scripts and a sha256 hash
// of each inline <script> in the doc, so no 'unsafe-inline'); styles allow
// 'unsafe-inline' because react-native-web/Uniwind inject styles at runtime,
// which cannot be hashed ahead of time. Everything else is same-origin.
func htmlCSP(html []byte) string {
	scriptSrc := append(append([]string{"'self'"}, castSenderScripts...), inlineScriptHashes(html)...)
	return strings.Join([]string{
		"default-src 'self'",
		"img-src 'self' data: blob:",
		"media-src 'self' blob:",
		"font-src 'self' data:",
		"style-src 'self' 'unsafe-inline'",
		"script-src " + strings.Join(scriptSrc, " "),
		"connect-src 'self'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
	}, "; ")
}

// inlineScriptHashes are the CSP sources of an HTML document's inline scripts
// ('sha256-<base64>', sorted, each once); a script with a src is no inline one.
func inlineScriptHashes(html []byte) []string {
	hashes := map[string]struct{}{}
	for _, m := range inlineScriptRE.FindAllSubmatch(html, -1) {
		if bytes.Contains(bytes.ToLower(m[1]), []byte("src=")) {
			continue // external script
		}
		sum := sha256.Sum256(m[2])
		hashes["'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'"] = struct{}{}
	}
	return sortedKeys(hashes)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// staticMux registers the handlers of static files (every route Register adds:
// pages and assets served from memory or web_dir) marked as such, so the API's
// per-IP rate limit can leave them out (IsStatic).
type staticMux struct{ mux *http.ServeMux }

func (m staticMux) Handle(pattern string, h http.Handler) {
	m.mux.Handle(pattern, staticHandler{Handler: h})
}

func (m staticMux) HandleFunc(pattern string, h http.HandlerFunc) { m.Handle(pattern, h) }

type staticHandler struct {
	http.Handler
	onlyRoot bool // the "/" catch-all: static for "/" itself, not its 404s
}

// IsStatic reports whether h, the handler the mux picked for r, is one of
// Register's static-file handlers for that request.
func IsStatic(h http.Handler, r *http.Request) bool {
	s, ok := h.(staticHandler)
	return ok && (!s.onlyRoot || r.URL.Path == "/")
}
