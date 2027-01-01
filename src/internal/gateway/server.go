// Package gateway is the local reverse proxy that sits between the public
// OpenTunnel bridge and the user's OpenCode server. It injects voice.js into
// OpenCode HTML, serves the embedded voice front-end under /__voice/, and
// forwards every other path (HTML, API, SSE, WebSocket) to OpenCode.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"yehopencodevoice/internal/tunnel"
	"yehopencodevoice/internal/voice"
)

// Config configures the local gateway server.
type Config struct {
	Listen      string
	UpstreamURL string
	ModelsDir   string
	// PushHandler, when set, serves the authenticated /__voice/push/* routes
	// (Web Push subscription + test endpoints owned by internal/push).
	PushHandler http.Handler
	// RecoveryHandler, when set, serves the /__recovery/* routes (verification
	// code pairing owned by internal/recovery). These live outside /__voice/
	// so the service worker never caches or intercepts them.
	RecoveryHandler http.Handler
	// RemoteHandler, when set, serves /__voice/remote/* (remote web control
	// owned by internal/remotecontrol).
	RemoteHandler http.Handler
	Logf          func(format string, args ...any)
}

// Server is the local voice gateway.
type Server struct {
	cfg        Config
	httpServer *http.Server
	listener   net.Listener
	proxy      http.Handler
	embedded   fs.FS
}

// New builds a gateway. Call Start to bind the listen address.
func New(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = "127.0.0.1:8099"
	}
	if strings.TrimSpace(cfg.UpstreamURL) == "" {
		return nil, errors.New("gateway: 未設定 OpenCode 位址")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	s := &Server{cfg: cfg, embedded: voice.Assets}
	if err := s.buildProxy(); err != nil {
		return nil, err
	}
	s.httpServer = &http.Server{
		Handler:           http.HandlerFunc(s.route),
		ReadHeaderTimeout: 15 * time.Second,
		// No WriteTimeout: SSE streams and WebSockets are long-lived.
		ErrorLog: log.New(logWriter{logf: cfg.Logf}, "", 0),
	}
	return s, nil
}

type logWriter struct{ logf func(string, ...any) }

func (l logWriter) Write(p []byte) (int, error) {
	l.logf("%s", strings.TrimSpace(string(p)))
	return len(p), nil
}

// Start binds the listen address and serves in the background.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	ln = &proxyProtocolListener{Listener: ln}
	s.listener = ln
	go func() {
		err := s.httpServer.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.cfg.Logf("本機閘道結束：%v", err)
		}
	}()
	return nil
}

// Addr returns the bound address once started.
func (s *Server) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.cfg.Listen
}

// Shutdown gracefully stops the gateway.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

// Handler returns the routed handler (used by tests).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.route)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if strings.HasPrefix(p, "/__voice/") {
		s.serveVoiceRoute(w, r)
		return
	}
	if p == "/__voice" {
		http.Redirect(w, r, "/__voice/ping", http.StatusTemporaryRedirect)
		return
	}
	if strings.HasPrefix(p, "/__recovery/") {
		if s.cfg.RecoveryHandler == nil {
			http.NotFound(w, r)
			return
		}
		s.cfg.RecoveryHandler.ServeHTTP(w, r)
		return
	}
	s.proxy.ServeHTTP(w, r)
}

func (s *Server) serveVoiceRoute(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/__voice/ping":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		// Health endpoint reports the overall product version, not the
		// independently versioned Voice module version.
		_, _ = w.Write([]byte("ok " + tunnel.Version + "\n"))
	case r.URL.Path == "/__voice/version":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"voice": voice.Version,
			"rev":   voice.ShellRev,
		})
	case strings.HasPrefix(r.URL.Path, "/__voice/sherpa/"):
		s.serveSherpa(w, r)
	case strings.HasPrefix(r.URL.Path, "/__voice/push/"):
		if s.cfg.PushHandler == nil {
			http.NotFound(w, r)
			return
		}
		s.cfg.PushHandler.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/__voice/remote/"):
		if s.cfg.RemoteHandler == nil {
			http.NotFound(w, r)
			return
		}
		s.cfg.RemoteHandler.ServeHTTP(w, r)
	default:
		s.serveEmbeddedAsset(w, r, strings.TrimPrefix(r.URL.Path, "/__voice/"))
	}
}

// serveSherpa serves the official sherpa-onnx WASM bundle (single-threaded
// vad-asr build with SenseVoice int8 + Silero VAD embedded in the .data file)
// from the local models directory. The phone downloads these files once and
// the service worker caches them.
func (s *Server) serveSherpa(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/__voice/sherpa/")
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		http.NotFound(w, r)
		return
	}
	// Only the expected bundle files are exposed.
	switch name {
	case "sherpa-onnx-wasm-main-vad-asr.js",
		"sherpa-onnx-wasm-main-vad-asr.wasm",
		"sherpa-onnx-wasm-main-vad-asr.data",
		"sherpa-onnx-asr.js",
		"sherpa-onnx-vad.js",
		"sherpa-onnx-online-stream.js":
	default:
		http.NotFound(w, r)
		return
	}
	if strings.TrimSpace(s.cfg.ModelsDir) == "" {
		http.Error(w, "model directory not configured", http.StatusNotFound)
		return
	}
	full := filepath.Join(s.cfg.ModelsDir, "sherpa", name)
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, "model asset not found: "+name, http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(name, ".wasm"):
		w.Header().Set("Content-Type", "application/wasm")
	case strings.HasSuffix(name, ".data"):
		w.Header().Set("Content-Type", "application/octet-stream")
	default:
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	http.ServeContent(w, r, name, st.ModTime(), f)
}
