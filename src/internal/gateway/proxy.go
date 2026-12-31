package gateway

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"yehopencodevoice/internal/voice"
)

func (s *Server) buildProxy() error {
	target, err := url.Parse(s.cfg.UpstreamURL)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("OpenCode 位址無效：%q", s.cfg.UpstreamURL)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		// NewSingleHostReverseProxy rewrites URL scheme/host but keeps
		// req.Host. OpenCode checks Origin against Host for session cookies, so
		// the public tunnel host must survive untouched.
		origDirector(req)
		// HTML routes need a plain body so voice.js can be injected. Static
		// assets and API routes keep the visitor's Accept-Encoding so upstream
		// can keep compressing them (OpenCode 2.6.x ships a ~29 MB WASM bundle
		// that is roughly 3x smaller with brotli).
		if needsIdentityEncoding(req) {
			req.Header.Set("Accept-Encoding", "identity")
		}
		req.Header.Del("X-Forwarded-Host")
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
	}
	rp.Transport = tr
	// Negative flush interval flushes every write immediately, required for
	// OpenCode's SSE streams and long-lived responses.
	rp.FlushInterval = -1
	rp.ModifyResponse = s.modifyResponse
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if s.cfg.Logf != nil {
			s.cfg.Logf("代理至 OpenCode 失敗（%s %s）：%v", r.Method, r.URL.Path, err)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "YehOpenCodeVoice：無法連線到 OpenCode 背景服務，請確認 OpenCode 桌面版已開啟。\n")
	}
	s.proxy = rp
	return nil
}

// needsIdentityEncoding reports whether the upstream request must ask for an
// uncompressed body. HTML pages live at extension-less routes ("/",
// "/session/...", "/auth/connect/..."), so those keep the old identity
// request. Static assets (anything with a file extension), API calls and the
// gateway's own /__voice and /__recovery routes pass the visitor's
// Accept-Encoding through untouched.
func needsIdentityEncoding(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return true
	}
	p := r.URL.Path
	for _, prefix := range []string{"/api", "/__voice", "/__recovery"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return false
		}
	}
	last := p
	if i := strings.LastIndex(last, "/"); i >= 0 {
		last = last[i+1:]
	}
	lower := strings.ToLower(last)
	if strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm") {
		return true
	}
	return !strings.Contains(last, ".")
}

const immutableAssetCacheControl = "public, max-age=31536000, immutable"

// isImmutableStaticAsset reports whether a proxied response is an OpenCode
// front-end asset whose URL is content-versioned and can therefore be cached
// by the browser without revalidation. OpenCode 2.6.x serves boot.js, app.js,
// app_bg.wasm and every snippets/ module with "?v=<build>" but marks them all
// "Cache-Control: no-cache", forcing dozens of conditional requests (and the
// ~10 MB WASM bundle) through OpenTunnel on each page load. Only versioned
// static files are rewritten; unversioned files (fonts/*.woff2,
// manifest.webmanifest, icons without "?v=") keep upstream's no-cache policy,
// and API routes are never touched.
func isImmutableStaticAsset(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	for _, prefix := range []string{"/api", "/__voice", "/__recovery"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return false
		}
	}
	if !hasStaticAssetExtension(p) {
		return false
	}
	if strings.TrimSpace(r.URL.Query().Get("v")) != "" {
		return true
	}
	return strings.HasPrefix(p, "/snippets/")
}

func hasStaticAssetExtension(p string) bool {
	lower := strings.ToLower(p)
	for _, ext := range []string{
		".js", ".mjs", ".wasm", ".css",
		".woff2", ".woff", ".ttf", ".otf",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico",
	} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func (s *Server) modifyResponse(resp *http.Response) error {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if ct == "" {
		// Missing Content-Type: keep treating the response as HTML so
		// voice.js injection still applies to untyped index responses.
		ct = strings.ToLower(mime.TypeByExtension(".html"))
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(ct), "text/html") {
		if resp.StatusCode == http.StatusOK && isImmutableStaticAsset(resp.Request) {
			resp.Header.Set("Cache-Control", immutableAssetCacheControl)
			resp.Header.Del("Pragma")
			resp.Header.Del("Expires")
		}
		return nil
	}
	// HTML routes are requested with identity encoding, but if upstream still
	// compressed the body with a codec we cannot decode (e.g. brotli), pass
	// it through untouched instead of corrupting it.
	if ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); ce != "" && ce != "identity" && ce != "gzip" {
		return nil
	}
	body, err := decodeBodyIfNeeded(resp)
	if err != nil {
		return fmt.Errorf("讀取 OpenCode HTML 失敗：%w", err)
	}
	if len(body) == 0 {
		return nil
	}
	_ = resp.Body.Close()
	body = injectVoiceHTML(body, voice.ShellRev)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
	resp.Header.Del("Content-MD5")
	resp.Header.Set("Cache-Control", "no-store")
	// A strict script-src without 'self' would block voice.js. OpenCode Web
	// currently has no such CSP, but relax self for our same-origin script if
	// a policy does mention script-src.
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "" {
		resp.Header.Set("Content-Security-Policy", relaxCSPForSelf(csp))
	}
	return nil
}

func relaxCSPForSelf(csp string) string {
	parts := strings.Split(csp, ";")
	changed := false
	for i, part := range parts {
		trimmed := strings.TrimSpace(part)
		lower := strings.ToLower(trimmed)
		if !strings.HasPrefix(lower, "script-src ") && lower != "script-src" {
			continue
		}
		if strings.Contains(trimmed, "'self'") {
			return csp
		}
		parts[i] = trimmed + " 'self'"
		changed = true
	}
	if changed {
		return strings.Join(parts, ";")
	}
	// If only default-src exists, add an explicit script-src that includes self
	// while keeping the original policy as fallback for other directives.
	return csp + "; script-src 'self'"
}

func (s *Server) serveEmbeddedAsset(w http.ResponseWriter, r *http.Request, name string) {
	name = strings.TrimPrefix(name, "/")
	if name == "" || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(s.embedded, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	etag := voice.AssetETag(name)
	if etag != "" {
		w.Header().Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("Cache-Control", "no-cache")
			if name == "sw.js" {
				w.Header().Set("Service-Worker-Allowed", "/__voice/")
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	ct := assetContentType(name)
	if name == "sw.js" {
		w.Header().Set("Service-Worker-Allowed", "/__voice/")
	}
	w.Header().Set("Cache-Control", "no-cache")
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// etagMatches reports whether an If-None-Match header lists the given strong
// ETag. Without a stored ETag on the asset this is never used.
func etagMatches(header, etag string) bool {
	if strings.TrimSpace(header) == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == etag || strings.TrimPrefix(p, "W/") == etag {
			return true
		}
	}
	return false
}

func assetContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".js"):
		return "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".webmanifest"):
		return "application/manifest+json; charset=utf-8"
	case strings.HasSuffix(name, ".svg"):
		return "image/svg+xml"
	case strings.HasSuffix(name, ".css"):
		return "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".html"):
		return "text/html; charset=utf-8"
	default:
		return ""
	}
}
