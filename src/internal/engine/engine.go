// Package engine wires together the OpenCode discovery/pairing client, the
// local voice gateway and the OpenTunnel runner. Both the Win32 control panel
// and the Windows service use the same Engine.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yehopencodevoice/internal/gateway"
	"yehopencodevoice/internal/opencode"
	"yehopencodevoice/internal/push"
	"yehopencodevoice/internal/recovery"
	"yehopencodevoice/internal/remotecontrol"
	"yehopencodevoice/internal/tunnel"
)

// Engine owns one running gateway + tunnel session.
type Engine struct {
	cfg   tunnel.Config
	paths tunnel.Paths
	logf  func(format string, args ...any)

	mu        sync.Mutex
	running   bool
	client    *opencode.Client
	info      opencode.Info
	gw        *gateway.Server
	lastErr   error
	startedAt time.Time
	done      chan struct{}
}

// New creates an Engine. The tunnel target is always the local gateway, never
// configured directly.
func New(cfg tunnel.Config, paths tunnel.Paths, logf func(format string, args ...any)) *Engine {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Engine{cfg: cfg, paths: paths, logf: logf}
}

// ModelsDir returns the directory containing models\sherpa.
func ModelsDir(paths tunnel.Paths) string {
	if v := strings.TrimSpace(os.Getenv("YEHOPENCODEVOICE_MODELS")); v != "" {
		return v
	}
	return filepath.Join(paths.Root, "models")
}

// SherpaBundleFiles lists the files required to start browser recognition.
func SherpaBundleFiles(modelsDir string) []string {
	base := filepath.Join(modelsDir, "sherpa")
	names := []string{
		"sherpa-onnx-wasm-main-vad-asr.js",
		"sherpa-onnx-wasm-main-vad-asr.wasm",
		"sherpa-onnx-wasm-main-vad-asr.data",
		"sherpa-onnx-asr.js",
		"sherpa-onnx-vad.js",
		"sherpa-onnx-online-stream.js",
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(base, n)
	}
	return out
}

// MissingBundleFiles reports which sherpa files are absent (empty = ready).
func MissingBundleFiles(modelsDir string) []string {
	var missing []string
	for _, f := range SherpaBundleFiles(modelsDir) {
		if st, err := os.Stat(f); err != nil || st.IsDir() || st.Size() == 0 {
			missing = append(missing, filepath.Base(f))
		}
	}
	return missing
}

type engineState struct {
	client *opencode.Client
	info   opencode.Info
	gw     *gateway.Server
}

// resolveOpenCode finds the shared OpenCode service and verifies it responds.
func (e *Engine) resolveOpenCode(ctx context.Context) (*opencode.Client, opencode.Info, error) {
	var svc opencode.Service
	var err error
	if strings.TrimSpace(e.cfg.OpenCodeURL) != "" {
		// Explicit URL from config.json; password comes from service.json.
		discovered, derr := opencode.Discover(e.cfg.OpenCodeServiceFile)
		if derr != nil {
			return nil, opencode.Info{}, derr
		}
		svc = discovered
		svc.URL = e.cfg.OpenCodeURL
	} else {
		svc, err = opencode.Discover(e.cfg.OpenCodeServiceFile)
		if err != nil {
			return nil, opencode.Info{}, err
		}
	}
	client := opencode.NewClient(svc)
	infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := client.Info(infoCtx)
	if err != nil {
		return nil, opencode.Info{}, fmt.Errorf("OpenCode 服務（%s）無法連線：%w", svc.URL, err)
	}
	e.logf("已連接 OpenCode 共享服務 %s（版本 %s，pid %d）", svc.URL, info.Version, info.PID)
	return client, info, nil
}

// Start launches the local gateway and the OpenTunnel runner. It returns
// after the gateway is bound and the OpenCode service has been verified; the
// tunnel then continues connecting in the background. Cancelling ctx stops
// both the tunnel and the gateway.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return errors.New("引擎已在執行中")
	}
	e.mu.Unlock()

	client, info, err := e.resolveOpenCode(ctx)
	if err != nil {
		e.setErr(err)
		return err
	}

	gatewayAddr := e.cfg.Gateway
	if strings.TrimSpace(gatewayAddr) == "" {
		gatewayAddr = tunnel.DefaultGatewayAddr
	}
	upstream := client.BaseURL
	var pushHandler http.Handler
	var pushSvc *push.Service
	pushQuota := e.cfg.PushQuota
	if e.cfg.PushQuotaInvalid || pushQuota < tunnel.MinPushQuota || pushQuota > tunnel.MaxPushQuota {
		e.logf("提醒：config.json 的 pushQuota 不合法（必須是 %d～%d 的整數），已改用預設值 %d",
			tunnel.MinPushQuota, tunnel.MaxPushQuota, tunnel.DefaultPushQuota)
		pushQuota = tunnel.DefaultPushQuota
	}
	if ps, perr := push.NewWithQuota(filepath.Join(e.paths.Root, "data", "push"), pushQuota, e.logf); perr != nil {
		e.logf("提醒：推播通知初始化失敗（%v）；其餘功能不受影響", perr)
	} else {
		pushSvc = ps
		opencodeBase := client.BaseURL
		pushSvc.SetAuth(func(r *http.Request) bool { return opencodeAuthorized(r, opencodeBase) })
		pushHandler = pushSvc.Handler()
	}
	recoveryPath := recovery.SettingsPath(e.paths.Config)
	recoverySvc := recovery.New(recovery.Options{
		Path:   recoveryPath,
		AdsDir: recovery.AdDir(e.paths.Root),
		Logf:   e.logf,
		Session: func(r *http.Request) bool {
			return opencodeAuthorized(r, upstream)
		},
		Pair: func(ctx context.Context) (string, int, error) {
			p, err := e.CreatePairing(ctx)
			if err != nil {
				return "", 0, err
			}
			return p.URL, p.ExpiresIn, nil
		},
	})
	remoteSvc := remotecontrol.New(remotecontrol.Options{
		DataDir: filepath.Join(e.paths.Root, "data", "remote-control"),
		Session: func(r *http.Request) bool { return opencodeAuthorized(r, upstream) },
		Logf:    e.logf,
	})
	gw, err := gateway.New(gateway.Config{
		Listen:          gatewayAddr,
		UpstreamURL:     upstream,
		ModelsDir:       ModelsDir(e.paths),
		PushHandler:     pushHandler,
		RecoveryHandler: recoverySvc.Handler(),
		RemoteHandler:   remoteSvc.Handler(),
		Logf:            e.logf,
	})
	if err != nil {
		remoteSvc.Close()
		e.setErr(err)
		return err
	}
	if err := gw.Start(); err != nil {
		remoteSvc.Close()
		err = fmt.Errorf("無法監聽本機閘道 %s：%w", gatewayAddr, err)
		e.setErr(err)
		return err
	}
	if err := remoteSvc.Publish(gw.Addr()); err != nil {
		e.logf("提醒：遠端網頁控制的本機控制資訊寫入失敗（%v）；AI 指令可能無法連線", err)
	}
	e.logf("本機閘道已啟動：http://%s → %s", gw.Addr(), upstream)
	if rs, rerr := recovery.LoadFile(recoveryPath); rerr != nil {
		e.logf("驗證碼配對：讀取 recovery.json 失敗（%v）；功能視為未啟用", rerr)
	} else if rs.Active() {
		e.logf("驗證碼配對：已啟用")
	}
	if missing := MissingBundleFiles(ModelsDir(e.paths)); len(missing) > 0 {
		e.logf("提醒：models\\sherpa 缺少 %d 個檔案（%s），請重新安裝本程式", len(missing), strings.Join(missing, ", "))
	}

	runCfg := e.cfg
	runCfg.Target = gw.Addr()

	done := make(chan struct{})
	e.mu.Lock()
	e.running = true
	e.client = client
	e.info = info
	e.gw = gw
	e.lastErr = nil
	e.startedAt = time.Now()
	e.done = done
	e.mu.Unlock()

	runner := tunnel.NewRunner(runCfg, e.paths, e.logf)
	if pushSvc != nil {
		e.logf("推播通知：Web Push 已啟用（每裝置推播額度 %d 次；OpenCode 完成工作、執行失敗或需要你回答問題時通知已訂閱的裝置）", pushQuota)
		go pushSvc.WatchOpenCode(ctx, client.BaseURL, client.Password)
		go pushSvc.RunMaintenance(ctx)
	}
	go func() {
		defer close(done)
		runErr := runner.Run(ctx)
		remoteSvc.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = gw.Shutdown(shutdownCtx)
		cancel()
		e.mu.Lock()
		e.running = false
		if runErr != nil {
			e.lastErr = runErr
		}
		e.mu.Unlock()
		if runErr != nil {
			e.logf("OpenTunnel／閘道引擎結束：%v", runErr)
		} else {
			e.logf("OpenTunnel／閘道引擎已停止")
		}
	}()
	return nil
}

// Run starts the engine and blocks until it stops or ctx is cancelled.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.Start(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	done := e.done
	e.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		<-done
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastErr != nil {
		return e.lastErr
	}
	return nil
}

// opencodeAuthorized checks whether OpenCode accepts the browser request's
// credentials. Push endpoints use it so only the paired browser (not an
// arbitrary visitor of the public tunnel URL) can register for notifications.
//
// OpenCode 2.4.x authenticates browsers with the session cookie issued by
// /auth/connect; 2.6.x keeps a per-browser token in localStorage and sends an
// Authorization header instead (no cookie). Forward whichever credential the
// browser supplied so both generations keep working.
func opencodeAuthorized(r *http.Request, baseURL string) bool {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	cookie := r.Header.Get("Cookie")
	if authz == "" && strings.TrimSpace(cookie) == "" {
		return false
	}
	if len(authz) > 16<<10 || len(cookie) > 32<<10 {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/info", nil)
	if err != nil {
		return false
	}
	// OpenCode names its session cookie after the port of the Host it was
	// issued for (opencode_session_<port>) and validates it against the
	// request's Host header. Preserve the public Host exactly like the reverse
	// proxy does, otherwise a legitimate browser session looks unauthenticated.
	req.Host = r.Host
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	if strings.TrimSpace(cookie) != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("Accept", "application/json")
	if ua := r.Header.Get("User-Agent"); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	hc := &http.Client{
		Timeout: 5 * time.Second,
		// Do not follow redirects (e.g. to a login page): only a 200 JSON
		// answer from /api/info counts as authenticated.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); !strings.HasPrefix(ct, "application/json") {
		return false
	}
	return strings.Contains(string(body), `"version"`)
}

func (e *Engine) setErr(err error) {
	e.mu.Lock()
	e.lastErr = err
	e.mu.Unlock()
}

// Running reports whether the engine is active.
func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

// PublicURL returns the current tunnel public URL from url.txt ("" if none).
func (e *Engine) PublicURL() string {
	data, err := os.ReadFile(e.paths.URLFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Status is a snapshot for the control panel.
type Status struct {
	Running         bool
	OpenCodeURL     string
	OpenCodeVersion string
	PublicURL       string
	GatewayAddr     string
	LastError       error
	BundleMissing   []string
	GatewayModelDir string
	BundleReady     bool
}

// Status returns the current engine state.
func (e *Engine) Status() Status {
	e.mu.Lock()
	st := Status{
		Running:         e.running,
		OpenCodeURL:     "",
		PublicURL:       e.PublicURL(),
		LastError:       e.lastErr,
		BundleMissing:   MissingBundleFiles(ModelsDir(e.paths)),
		GatewayModelDir: ModelsDir(e.paths),
	}
	if e.client != nil {
		st.OpenCodeURL = e.client.BaseURL
	}
	st.OpenCodeVersion = e.info.Version
	if e.gw != nil {
		st.GatewayAddr = e.gw.Addr()
	}
	st.BundleReady = len(st.BundleMissing) == 0
	e.mu.Unlock()
	return st
}

// Pairing is a freshly minted one-time pairing link.
type Pairing struct {
	Code      string
	URL       string
	ExpiresAt time.Time
	ExpiresIn int
}

// CreatePairing asks the attached OpenCode server for a fresh one-time code
// and wraps it in a link on our own public tunnel origin. Redemption is still
// handled by OpenCode itself at GET /auth/connect/:code.
func (e *Engine) CreatePairing(ctx context.Context) (Pairing, error) {
	e.mu.Lock()
	client := e.client
	running := e.running
	e.mu.Unlock()
	if !running || client == nil {
		return Pairing{}, errors.New("引擎尚未啟動")
	}
	publicURL := e.PublicURL()
	if publicURL == "" {
		return Pairing{}, errors.New("OpenTunnel 尚未取得公開網址，請稍候再試")
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	code, err := client.CreatePairing(pctx)
	if err != nil {
		return Pairing{}, err
	}
	link, err := opencode.PublicPairURL(publicURL, code.Code)
	if err != nil {
		return Pairing{}, err
	}
	return Pairing{
		Code:      code.Code,
		URL:       link,
		ExpiresAt: code.ExpiresAt(),
		ExpiresIn: code.ExpiresIn,
	}, nil
}
