package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"yehopencodevoice/internal/tunnel"
	"yehopencodevoice/internal/voice"
)

func newTestGateway(t *testing.T, upstream http.HandlerFunc) (*httptest.Server, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	gw, err := New(Config{Listen: "127.0.0.1:0", UpstreamURL: up.URL})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	if err := gw.Start(); err != nil {
		t.Fatalf("gateway.Start: %v", err)
	}
	gwSrv := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		gwSrv.Close()
		_ = gw.Shutdown(context.Background())
	})
	return gwSrv, up
}

func TestInjectsVoiceScriptIntoHTML(t *testing.T) {
	var gotAcceptEncoding, gotHost string
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotHost = r.Host
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("ETag", `"abc"`)
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>OpenCode</title></head><body><div id="root"></div></body></html>`)
	})

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	html := string(body)
	if gotAcceptEncoding != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity", gotAcceptEncoding)
	}
	if gotHost != strings.TrimPrefix(gw.URL, "http://") {
		t.Fatalf("upstream Host = %q, want gateway host %q", gotHost, strings.TrimPrefix(gw.URL, "http://"))
	}
	wantScript := `<script src="/__voice/voice.js?v=` + voice.ShellRev + `" data-rev="` + voice.ShellRev + `" defer></script>`
	if !strings.Contains(html, wantScript) {
		t.Fatalf("voice.js script not injected with rev %s: %s", voice.ShellRev, html)
	}
	if !strings.Contains(html, `rel="manifest"`) {
		t.Fatalf("manifest link not injected: %s", html)
	}
	if strings.Index(html, "voice.js") > strings.Index(html, "</body>") {
		t.Fatalf("script not inside body: %s", html)
	}
	if resp.Header.Get("ETag") != "" {
		t.Fatalf("ETag should be dropped after rewriting HTML")
	}
	if got := resp.Header.Get("Content-Length"); got == "" || got != itoa(len(html)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(html))
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding should be empty after rewrite")
	}
}

func TestInjectsIntoGzippedHTML(t *testing.T) {
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, `<html><head></head><body>hi</body></html>`)
		_ = zw.Close()
	})
	resp, err := http.Get(gw.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding should be removed")
	}
	if !bytes.Contains(body, []byte(`/__voice/voice.js`)) {
		t.Fatalf("script not injected into formerly gzipped HTML: %s", body)
	}
}

func TestInjectsIntoHTMLWithoutContentType(t *testing.T) {
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		// Suppress Go's automatic Content-Type sniffing so the upstream
		// response really reaches the gateway without a Content-Type header.
		w.Header()["Content-Type"] = nil
		_, _ = io.WriteString(w, `<!doctype html><html><head></head><body>hi</body></html>`)
	})
	resp, err := http.Get(gw.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte(`/__voice/voice.js`)) {
		t.Fatalf("script not injected into HTML without Content-Type: %s", body)
	}
}

func TestLeavesNonHTMLAndAPIsUntouched(t *testing.T) {
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"hello":"world"}`)
		case "/auth/connect/abc":
			http.SetCookie(w, &http.Cookie{Name: "opencode_session_1", Value: "tok", Path: "/"})
			http.Redirect(w, r, "/", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<html><body>cannot touch this</body></html>`)
		}
	})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.Get(gw.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != `{"hello":"world"}` || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("API response changed: %q %q", resp.Header.Get("Content-Type"), body)
	}

	resp, err = client.Get(gw.URL + "/auth/connect/abc")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
		t.Fatalf("redirect changed: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(resp.Cookies()) != 1 || resp.Cookies()[0].Name != "opencode_session_1" {
		t.Fatalf("Set-Cookie changed: %v", resp.Header.Values("Set-Cookie"))
	}

	resp, err = client.Get(gw.URL + "/broken")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(body), "cannot touch this") {
		t.Fatalf("500 HTML should pass through untouched, got %d %q", resp.StatusCode, body)
	}
}

func TestVoiceAssetsServed(t *testing.T) {
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	resp, err := http.Get(gw.URL + "/__voice/ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok "+tunnel.Version+"\n" {
		t.Fatalf("ping failed: %d %q (want product version %s)", resp.StatusCode, body, tunnel.Version)
	}
	for path, wantCT := range map[string]string{
		"/__voice/voice.js":             "text/javascript",
		"/__voice/sherpa-worker.js":     "text/javascript",
		"/__voice/opencc-cn2t.js":       "text/javascript",
		"/__voice/sw.js":                "text/javascript",
		"/__voice/manifest.webmanifest": "application/manifest+json",
		"/__voice/icon.svg":             "image/svg+xml",
	} {
		resp, err := http.Get(gw.URL + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		etag := resp.Header.Get("ETag")
		resp.Body.Close()
		if resp.StatusCode != 200 || len(b) == 0 {
			t.Fatalf("%s: HTTP %d len %d", path, resp.StatusCode, len(b))
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), wantCT) {
			t.Fatalf("%s Content-Type = %q, want %q", path, resp.Header.Get("Content-Type"), wantCT)
		}
		wantETag := voice.AssetETag(strings.TrimPrefix(path, "/__voice/"))
		if etag == "" || etag != wantETag {
			t.Fatalf("%s ETag = %q, want %q", path, etag, wantETag)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("%s Cache-Control = %q, want no-cache", path, cc)
		}
		req, _ := http.NewRequest(http.MethodGet, gw.URL+path, nil)
		req.Header.Set("If-None-Match", etag)
		resp2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s revalidate: %v", path, err)
		}
		b2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusNotModified || len(b2) != 0 {
			t.Fatalf("%s If-None-Match = HTTP %d len %d, want 304 empty", path, resp2.StatusCode, len(b2))
		}
	}
	// Version endpoint reports the embedded voice version and shell revision.
	resp, err = http.Get(gw.URL + "/__voice/version")
	if err != nil {
		t.Fatal(err)
	}
	var ver map[string]string
	err = json.NewDecoder(resp.Body).Decode(&ver)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || ver["voice"] != voice.Version || ver["rev"] != voice.ShellRev || len(voice.ShellRev) != 16 {
		t.Fatalf("/__voice/version = %d %v (want voice %s rev %s)", resp.StatusCode, ver, voice.Version, voice.ShellRev)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("/__voice/version Cache-Control = %q, want no-store", cc)
	}
	// Path traversal must not expose files outside the embedded bundle.
	resp, err = http.Get(gw.URL + "/__voice/../voice/embed.go")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatalf("traversal returned 200")
	}
}

func TestCSPRelaxedWhenScriptSrcPresent(t *testing.T) {
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'nonce-x'")
		_, _ = io.WriteString(w, `<html><head></head><body>x</body></html>`)
	})
	resp, err := http.Get(gw.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'nonce-x' 'self'") {
		t.Fatalf("CSP not relaxed: %q", csp)
	}
}

func TestPushRoutesDelegatedToHandler(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer up.Close()
	gw, err := New(Config{
		Listen:      "127.0.0.1:0",
		UpstreamURL: up.URL,
		PushHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"path":"`+r.URL.Path+`"}`)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/__voice/push/status")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"path":"/__voice/push/status"`) {
		t.Fatalf("push route not delegated: %d %q", resp.StatusCode, body)
	}

	// Without a PushHandler the routes are 404 (not the embedded asset 404 HTML).
	gw2, err := New(Config{Listen: "127.0.0.1:0", UpstreamURL: up.URL})
	if err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(gw2.Handler())
	defer srv2.Close()
	resp, err = http.Get(srv2.URL + "/__voice/push/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("push route without handler = %d", resp.StatusCode)
	}
}

func TestAssetAndAPIRequestsKeepCompression(t *testing.T) {
	seen := map[string]string{}
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path] = r.Header.Get("Accept-Encoding")
		switch r.URL.Path {
		case "/app_bg.wasm":
			w.Header().Set("Content-Type", "application/wasm")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, "fake-brotli-bytes")
		case "/api/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":"2.6.7"}`)
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<html><head></head><body>ok</body></html>`)
		}
	})

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	for _, path := range []string{"/app_bg.wasm?v=abc", "/api/info"} {
		req, _ := http.NewRequest(http.MethodGet, gw.URL+path, nil)
		req.Header.Set("Accept-Encoding", "br, gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: HTTP %d", path, resp.StatusCode)
		}
		if path == "/app_bg.wasm?v=abc" {
			if resp.Header.Get("Content-Encoding") != "br" || string(body) != "fake-brotli-bytes" {
				t.Fatalf("wasm response was rewritten: CE=%q body=%q", resp.Header.Get("Content-Encoding"), body)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != immutableAssetCacheControl {
				t.Fatalf("wasm Cache-Control = %q, want %q", cc, immutableAssetCacheControl)
			}
		} else if cc := resp.Header.Get("Cache-Control"); cc == immutableAssetCacheControl {
			t.Fatalf("API response unexpectedly marked immutable: %q", cc)
		}
	}
	if got := seen["/app_bg.wasm"]; got != "br, gzip" {
		t.Fatalf("asset upstream Accept-Encoding = %q, want br, gzip", got)
	}
	if got := seen["/api/info"]; got != "br, gzip" {
		t.Fatalf("API upstream Accept-Encoding = %q, want br, gzip", got)
	}

	// Extension-less HTML routes still ask for an uncompressed body.
	for _, path := range []string{"/", "/session/abc", "/auth/connect/code123"} {
		req, _ := http.NewRequest(http.MethodGet, gw.URL+path, nil)
		req.Header.Set("Accept-Encoding", "br, gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := seen[path]; got != "identity" {
			t.Fatalf("%s upstream Accept-Encoding = %q, want identity", path, got)
		}
		if !strings.Contains(string(body), "/__voice/voice.js") {
			t.Fatalf("%s: HTML not injected: %s", path, body)
		}
	}
}

func TestVersionedStaticAssetsGetImmutableCache(t *testing.T) {
	const upstreamCC = "no-cache"
	gw, _ := newTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", upstreamCC)
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.Header().Set("ETag", `"asset-etag"`)
		switch {
		case strings.HasSuffix(r.URL.Path, ".wasm"):
			w.Header().Set("Content-Type", "application/wasm")
		case strings.HasSuffix(r.URL.Path, ".js"):
			w.Header().Set("Content-Type", "text/javascript")
		case strings.HasSuffix(r.URL.Path, ".woff2"):
			w.Header().Set("Content-Type", "font/woff2")
		case strings.HasSuffix(r.URL.Path, ".webmanifest"):
			w.Header().Set("Content-Type", "application/manifest+json")
		case strings.HasSuffix(r.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
		case strings.HasSuffix(r.URL.Path, ".ico"):
			w.Header().Set("Content-Type", "image/x-icon")
		default:
			w.Header().Set("Content-Type", "text/plain")
		}
		if r.URL.Path == "/missing.js" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "asset")
	})

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	cases := []struct {
		method    string
		path      string
		immutable bool
	}{
		{http.MethodGet, "/boot.js?v=cd7faa4b7f86", true},
		{http.MethodGet, "/app.js?v=cd7faa4b7f86", true},
		{http.MethodGet, "/app_bg.wasm?v=cd7faa4b7f86", true},
		{http.MethodGet, "/chunk-loader.js?v=cd7faa4b7f86", true},
		{http.MethodGet, "/snippets/rune-bcdf3621eaa7cec8/src/platform/web/bridge.js?v=cd7faa4b7f86", true},
		{http.MethodGet, "/snippets/rune-bcdf3621eaa7cec8/src/platform/web/bridge.js", true},
		{http.MethodHead, "/app.js?v=cd7faa4b7f86", true},
		// Unversioned files keep upstream's no-cache: fonts, manifest, icons
		// and assets requested without the build hash may change in place.
		{http.MethodGet, "/app.js", false},
		{http.MethodGet, "/app.js?v=", false},
		{http.MethodGet, "/fonts/InterVariable.woff2", false},
		{http.MethodGet, "/manifest.webmanifest", false},
		{http.MethodGet, "/icons/favicon-32.png", false},
		{http.MethodGet, "/favicon.ico", false},
		// APIs, non-GET methods and non-200 responses are never rewritten.
		{http.MethodGet, "/api/info", false},
		{http.MethodGet, "/api/asset.js?v=cd7faa4b7f86", false},
		{http.MethodPost, "/app.js?v=cd7faa4b7f86", false},
		{http.MethodGet, "/missing.js?v=cd7faa4b7f86", false},
	}
	for _, tc := range cases {
		req, _ := http.NewRequest(tc.method, gw.URL+tc.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		cc := resp.Header.Get("Cache-Control")
		if tc.immutable {
			if cc != immutableAssetCacheControl {
				t.Errorf("%s %s Cache-Control = %q, want %q", tc.method, tc.path, cc, immutableAssetCacheControl)
			}
			if resp.Header.Get("Pragma") != "" || resp.Header.Get("Expires") != "" {
				t.Errorf("%s %s kept stale Pragma/Expires: %q / %q", tc.method, tc.path, resp.Header.Get("Pragma"), resp.Header.Get("Expires"))
			}
			if resp.Header.Get("ETag") != `"asset-etag"` {
				t.Errorf("%s %s ETag = %q, want preserved", tc.method, tc.path, resp.Header.Get("ETag"))
			}
		} else if cc != upstreamCC {
			t.Errorf("%s %s Cache-Control = %q, want upstream %q", tc.method, tc.path, cc, upstreamCC)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
