// Package remotecontrol implements the YehOpenCodeVoice remote web control
// plugin backend: an AI-facing CLI submits one ego lite Page, the page is
// switched to a 390x844 mobile emulation by a bridge script running inside
// ego-browser, and the paired OpenCode Web browser may open a WebSocket to
// view and operate exactly that Page through raw CDP. Frames and input only
// flow while the browser has the remote view open.
package remotecontrol

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// MobileWidth and MobileHeight are the CSS viewport of the emulated phone.
	MobileWidth  = 390
	MobileHeight = 844
	// JPEGQuality and MaxFPS cap the screencast stream. Frames are 390x844
	// (deviceScaleFactor 1) and only produced while a viewer is connected.
	JPEGQuality = 55
	MaxFPS      = 8

	// ReadyTimeout is how long a submitted page may take to connect back.
	ReadyTimeout = 25 * time.Second
	// TicketTTL is the lifetime of a one-time browser viewing ticket.
	TicketTTL = 30 * time.Second
	// reclaimWait bounds how long the CLI waits for the bridge to restore the
	// page before returning control to the AI.
	reclaimWait = 6 * time.Second

	maxViewerText = 64 << 10
	maxBridgeMsg  = 4 << 20
)

var (
	spaceRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,128}$`)
	pageRe  = regexp.MustCompile(`^p[0-9]{1,3}$`)
)

// Options configures a remote-control service.
type Options struct {
	// DataDir is the shared data directory (e.g. C:\YehOpenCodeVoice\data\remote-control).
	DataDir string
	// Session reports whether the browser request carries a valid OpenCode
	// session (same check as the push endpoints).
	Session func(r *http.Request) bool
	Logf    func(format string, args ...any)
	Now     func() time.Time
	// Launch starts the bridge script for the current submission. Production
	// leaves it nil (locate and launch ego-browser with the elevated-session
	// fallback); tests override it to avoid spawning a real browser.
	Launch func(scriptPath string) error
	// EgoCheck reports whether ego lite (ego-browser) is installed at the
	// default install location and its version. Production leaves it nil
	// (egoLiteStatus); tests override it to simulate a missing install.
	EgoCheck func() (bool, string)
}

type bridgeConn struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (b *bridgeConn) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = b.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return b.conn.WriteMessage(websocket.TextMessage, data)
}

type viewerConn struct {
	conn      *websocket.Conn
	frames    chan []byte
	texts     chan []byte
	closed    chan struct{}
	closeOnce sync.Once
	wmu       sync.Mutex
}

func (v *viewerConn) writeMessage(mt int, data []byte) error {
	v.wmu.Lock()
	defer v.wmu.Unlock()
	select {
	case <-v.closed:
		return errors.New("viewer closed")
	default:
	}
	_ = v.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return v.conn.WriteMessage(mt, data)
}

// sendEnded writes the terminal "ended" message synchronously so it is on the
// wire before close() tears the connection down.
func (v *viewerConn) sendEnded(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_ = v.writeMessage(websocket.TextMessage, data)
}

func newViewer(conn *websocket.Conn) *viewerConn {
	return &viewerConn{
		conn:   conn,
		frames: make(chan []byte, 1),
		texts:  make(chan []byte, 16),
		closed: make(chan struct{}),
	}
}

func (v *viewerConn) close() {
	v.closeOnce.Do(func() {
		close(v.closed)
		_ = v.conn.Close()
	})
}

func (v *viewerConn) sendJSON(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case <-v.closed:
		return
	default:
	}
	select {
	case v.texts <- data:
	default:
	}
}

// offer keeps only the newest frame: an old waiting frame is discarded rather
// than queued, so a slow link never builds a backlog.
func (v *viewerConn) offer(frame []byte) {
	select {
	case <-v.closed:
		return
	default:
	}
	select {
	case v.frames <- frame:
		return
	default:
	}
	select {
	case <-v.frames:
	default:
	}
	select {
	case v.frames <- frame:
	default:
	}
}

func (v *viewerConn) writePump() {
	for {
		select {
		case <-v.closed:
			return
		case frame := <-v.frames:
			if err := v.writeMessage(websocket.BinaryMessage, frame); err != nil {
				v.close()
				return
			}
		case msg := <-v.texts:
			if err := v.writeMessage(websocket.TextMessage, msg); err != nil {
				v.close()
				return
			}
		}
	}
}

type session struct {
	space        string
	page         string
	bridgeTicket string
	createdAt    time.Time

	bridge     *bridgeConn
	viewer     *viewerConn
	ready      bool
	title      string
	url        string
	canBack    bool
	canForward bool

	readyTimer  *time.Timer
	reclaimedCh chan struct{}
	reclaimOnce sync.Once
	doneCh      chan struct{}
	doneOnce    sync.Once
}

func (s *session) signalReclaimed() { s.reclaimOnce.Do(func() { close(s.reclaimedCh) }) }
func (s *session) signalDone()      { s.doneOnce.Do(func() { close(s.doneCh) }) }

type viewerTicket struct {
	sess    *session
	expires time.Time
}

// Service is the remote-control backend. It implements the HTTP routes under
// /__voice/remote/ (browser endpoints and CLI/bridge endpoints) and keeps the
// state of the single page currently handed over to the user.
type Service struct {
	opts Options

	mu        sync.Mutex
	cliToken  string
	baseURL   string
	session   *session
	tickets   map[string]viewerTicket
	lastError string
	resetting bool
	closed    bool
}

// New creates a service with a fresh CLI token.
func New(opts Options) *Service {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DataDir == "" {
		opts.DataDir = filepath.Join(os.TempDir(), "yeh-remote-control")
	}
	return &Service{
		opts:     opts,
		cliToken: randomToken(24),
		tickets:  make(map[string]viewerTicket),
	}
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func (s *Service) logf(format string, args ...any) { s.opts.Logf(format, args...) }

func (s *Service) egoStatus() (bool, string) {
	if s.opts.EgoCheck != nil {
		return s.opts.EgoCheck()
	}
	return egoLiteStatus()
}

// Publish records the loopback gateway address, writes engine.json so the CLI
// can find the running engine, and prepares the bridge session directory.
func (s *Service) Publish(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("remotecontrol: empty gateway address")
	}
	if ok, _ := s.egoStatus(); !ok {
		s.logf("遠端網頁控制：未偵測到 ego lite（ego-browser，僅支援官方預設安裝位置）；遠端功能維持停用，其餘語音與推播功能不受影響")
	}
	if err := os.MkdirAll(s.opts.DataDir, 0o700); err != nil {
		return err
	}
	base := "http://" + addr
	s.mu.Lock()
	s.baseURL = base
	token := s.cliToken
	s.mu.Unlock()
	info := engineInfo{URL: base, Token: token}
	data, _ := json.Marshal(info)
	tmp := filepath.Join(s.opts.DataDir, "engine.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.opts.DataDir, "engine.json"))
}

type engineInfo struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// Close ends any handed-over session, asks the bridge to restore the page and
// removes engine.json if it still belongs to this service instance.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	sess := s.session
	s.session = nil
	token := s.cliToken
	s.mu.Unlock()

	if sess != nil {
		if sess.readyTimer != nil {
			sess.readyTimer.Stop()
		}
		s.mu.Lock()
		v := sess.viewer
		sess.viewer = nil
		b := sess.bridge
		s.mu.Unlock()
		if v != nil {
			v.sendEnded(endedMessage("closed", "本工具主機已停止遠端控制。"))
			v.close()
		}
		if b != nil {
			_ = b.writeJSON(map[string]any{"type": "reclaim"})
		}
	}

	path := filepath.Join(s.opts.DataDir, "engine.json")
	if data, err := os.ReadFile(path); err == nil {
		var info engineInfo
		if json.Unmarshal(data, &info) == nil && info.Token == token {
			_ = os.Remove(path)
		}
	}
}

func endedMessage(reason, message string) map[string]any {
	return map[string]any{"type": "ended", "reason": reason, "message": message}
}

// Handler serves /__voice/remote/*.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/__voice/remote/status":
		s.handleStatus(w, r)
	case "/__voice/remote/ticket":
		s.handleTicket(w, r)
	case "/__voice/remote/reset":
		s.handleReset(w, r)
	case "/__voice/remote/ws":
		s.handleViewerWS(w, r)
	case "/__voice/remote/cli/submit":
		s.handleCLISubmit(w, r)
	case "/__voice/remote/cli/reclaim":
		s.handleCLIReclaim(w, r)
	case "/__voice/remote/cli/status":
		s.handleCLIStatus(w, r)
	case "/__voice/remote/bridge":
		s.handleBridgeWS(w, r)
	default:
		writeErr(w, http.StatusNotFound, "找不到遠端控制端點")
	}
}

func (s *Service) browserAuthorized(r *http.Request) bool {
	return s.opts.Session != nil && s.opts.Session(r)
}

func (s *Service) cliAuthorized(r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(got) > 7 && strings.EqualFold(got[:7], "Bearer ") {
		got = strings.TrimSpace(got[7:])
	}
	if got == "" {
		return false
	}
	s.mu.Lock()
	want := s.cliToken
	s.mu.Unlock()
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// ---------- browser endpoints ----------

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.browserAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "尚未登入 OpenCode 網頁版")
		return
	}
	s.mu.Lock()
	ready := s.session != nil && s.session.ready
	title := ""
	if s.session != nil {
		title = s.session.title
	}
	lastErr := s.lastError
	resetting := s.resetting
	s.mu.Unlock()
	egoInstalled, egoVersion := s.egoStatus()
	resp := map[string]any{
		"ready":        ready,
		"title":        title,
		"resetting":    resetting,
		"egoInstalled": egoInstalled,
		"egoVersion":   egoVersion,
	}
	if !ready && !resetting && lastErr != "" {
		resp["error"] = lastErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleReset lets the paired browser rebuild the currently submitted page
// (reclaim the old bridge, submit the same Space/page again, relaunch the
// bridge) without going through the AI or the CLI.
func (s *Service) handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.browserAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "尚未登入 OpenCode 網頁版")
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		writeErr(w, http.StatusServiceUnavailable, "遠端控制服務已停止")
		return
	}
	if s.resetting {
		s.mu.Unlock()
		writeErr(w, http.StatusConflict, "正在重新調整遠端畫面，請稍候。")
		return
	}
	sess := s.session
	if sess == nil || sess.space == "" || sess.page == "" {
		s.mu.Unlock()
		writeErr(w, http.StatusConflict, "目前沒有已提交的分頁，請先請 AI 提交分頁。")
		return
	}
	s.resetting = true
	s.lastError = ""
	space, page := sess.space, sess.page
	s.mu.Unlock()

	go s.runReset(space, page)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"resetting": true,
		"message":   "已開始重新調整遠端畫面；完成後請再按「開始遠端控制」。",
	})
}

func (s *Service) setLastError(msg string) {
	s.mu.Lock()
	s.lastError = msg
	s.mu.Unlock()
}

// runReset reclaims the current page and submits the same Space/page again.
// It runs in the background; the browser polls /status for completion.
func (s *Service) runReset(space, page string) {
	defer func() {
		s.mu.Lock()
		s.resetting = false
		s.mu.Unlock()
	}()
	s.logf("遠端控制：使用者要求重新調整遠端畫面")
	s.reclaimCurrent("resetting", "正在重新調整遠端畫面，遠端控制已暫停。")
	if s.isClosed() {
		return
	}
	sess, scriptPath, err := s.submitSession(space, page)
	if err != nil {
		s.setLastError(err.Error())
		s.logf("遠端控制：重新調整時無法重新提交分頁")
		return
	}
	if err := s.launchBridge(scriptPath, sess); err != nil {
		if cur := s.reclaimCurrent("failed", "遠端控制無法重新開始，請回到對話請 AI 重新提交分頁。"); cur != nil {
			_ = cur
		}
		s.setLastError("無法重新啟動遠端畫面：" + err.Error())
		s.logf("遠端控制：重新調整時無法啟動橋接")
		return
	}
	s.logf("遠端控制：已重新提交 Space %s 的 %s 分頁，等待分頁就緒", space, page)
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// launchBridge starts the bridge for a session. Without an injected launcher
// it mirrors the CLI: elevated processes launch through explorer.exe (medium
// integrity) and fall back to a direct launch when the bridge does not connect.
func (s *Service) launchBridge(scriptPath string, sess *session) error {
	if s.opts.Launch != nil {
		return s.opts.Launch(scriptPath)
	}
	ego, err := locateEgoBrowser()
	if err != nil {
		return err
	}
	if err := launchBridge(ego, scriptPath); err != nil {
		return err
	}
	if isElevated() {
		connected := false
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			connected = s.session == sess && sess.bridge != nil
			s.mu.Unlock()
			if connected {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !connected {
			_ = launchBridgeDirect(ego, scriptPath)
		}
	}
	return nil
}

func (s *Service) handleTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.browserAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "尚未登入 OpenCode 網頁版")
		return
	}
	now := s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil || !s.session.ready {
		writeErr(w, http.StatusConflict, "目前沒有待接管的分頁")
		return
	}
	for k, t := range s.tickets {
		if now.After(t.expires) {
			delete(s.tickets, k)
		}
	}
	ticket := randomToken(24)
	s.tickets[ticket] = viewerTicket{sess: s.session, expires: now.Add(TicketTTL)}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expiresIn": int(TicketTTL / time.Second)})
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  8192,
	WriteBufferSize: 32768,
	CheckOrigin:     func(*http.Request) bool { return true },
}

func (s *Service) handleViewerWS(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		writeErr(w, http.StatusForbidden, "缺少連線票證")
		return
	}
	now := s.opts.Now()
	s.mu.Lock()
	vt, ok := s.tickets[ticket]
	if ok {
		delete(s.tickets, ticket)
	}
	valid := ok && now.Before(vt.expires) && s.session == vt.sess && vt.sess.ready && !s.closed
	s.mu.Unlock()
	if !valid {
		writeErr(w, http.StatusForbidden, "連線票證無效或已過期")
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	v := newViewer(conn)
	sess := vt.sess

	s.mu.Lock()
	if s.session != sess || !sess.ready || s.closed {
		s.mu.Unlock()
		v.sendEnded(endedMessage("closed", "待接管的分頁已不存在。"))
		v.close()
		return
	}
	old := sess.viewer
	sess.viewer = v
	bridge := sess.bridge
	title := sess.title
	pageURL := sess.url
	canBack := sess.canBack
	canForward := sess.canForward
	s.mu.Unlock()

	if old != nil {
		old.sendEnded(endedMessage("replaced", "已由另一個視窗接手遠端控制。"))
		old.close()
	}
	if bridge == nil {
		v.sendEnded(endedMessage("closed", "遠端控制連線已中斷。"))
		v.close()
		return
	}
	go v.writePump()
	v.sendJSON(map[string]any{"type": "state", "title": title, "url": pageURL, "canBack": canBack, "canForward": canForward})
	_ = bridge.writeJSON(map[string]any{"type": "start"})

	defer func() {
		s.mu.Lock()
		cur := sess.viewer == v
		var b *bridgeConn
		if cur {
			sess.viewer = nil
			b = sess.bridge
		}
		s.mu.Unlock()
		v.close()
		if cur && b != nil {
			_ = b.writeJSON(map[string]any{"type": "stop"})
		}
	}()

	conn.SetReadLimit(maxViewerText)
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		var in inputMsg
		if json.Unmarshal(data, &in) != nil {
			continue
		}
		if in.Type == "nav" {
			if !validNav(&in) {
				continue
			}
			s.mu.Lock()
			cur := sess.viewer == v
			b := sess.bridge
			s.mu.Unlock()
			if !cur || b == nil {
				continue
			}
			_ = b.writeJSON(map[string]any{
				"type":   "nav",
				"action": in.Action,
				"url":    strings.TrimSpace(in.URL),
			})
			continue
		}
		if in.Type != "input" || !validInput(&in) {
			continue
		}
		s.mu.Lock()
		cur := sess.viewer == v
		b := sess.bridge
		s.mu.Unlock()
		if !cur || b == nil {
			continue
		}
		_ = b.writeJSON(map[string]any{
			"type":   "input",
			"kind":   in.Kind,
			"x":      in.X,
			"y":      in.Y,
			"deltaX": in.DeltaX,
			"deltaY": in.DeltaY,
			"text":   in.Text,
			"key":    in.Key,
		})
	}
}

type inputMsg struct {
	Type   string  `json:"type"`
	Kind   string  `json:"kind"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	DeltaX float64 `json:"deltaX"`
	DeltaY float64 `json:"deltaY"`
	Text   string  `json:"text"`
	Key    string  `json:"key"`
	Action string  `json:"action"`
	URL    string  `json:"url"`
}

// validNav accepts the viewer's custom browser controls: back / forward /
// reload and an explicit http(s) address. Anything else is ignored.
func validNav(in *inputMsg) bool {
	switch in.Action {
	case "back", "forward", "reload":
		return true
	case "goto":
		u := strings.TrimSpace(in.URL)
		if len(u) == 0 || len(u) > 2048 {
			return false
		}
		low := strings.ToLower(u)
		return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
	}
	return false
}

func validInput(in *inputMsg) bool {
	finite := func(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
	if !finite(in.X) || !finite(in.Y) || !finite(in.DeltaX) || !finite(in.DeltaY) {
		return false
	}
	switch in.Kind {
	case "touchStart", "touchMove", "touchEnd", "scroll":
		return true
	case "insertText":
		return in.Text != "" && len(in.Text) <= 4000
	case "key":
		switch in.Key {
		case "Enter", "Backspace", "Tab", "Escape", "Delete", "ArrowLeft", "ArrowUp", "ArrowRight", "ArrowDown", "Home", "End":
			return true
		}
		return false
	}
	return false
}

// ---------- bridge endpoint ----------

type bridgeMsg struct {
	Type       string `json:"type"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	CanBack    bool   `json:"canBack"`
	CanForward bool   `json:"canForward"`
	Error      string `json:"error"`
	Action     string `json:"action"`
}

func (s *Service) handleBridgeWS(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		writeErr(w, http.StatusForbidden, "缺少橋接票證")
		return
	}
	s.mu.Lock()
	sess := s.session
	ok := sess != nil && sess.bridgeTicket == ticket && sess.bridge == nil && !s.closed
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusForbidden, "橋接票證無效")
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	bc := &bridgeConn{conn: conn}
	s.mu.Lock()
	if s.session != sess || sess.bridge != nil || s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	sess.bridge = bc
	s.mu.Unlock()
	s.logf("遠端控制：分頁橋接已連線")

	defer func() {
		_ = conn.Close()
		s.bridgeDetached(sess, bc)
	}()

	conn.SetReadLimit(maxBridgeMsg)
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if mt == websocket.BinaryMessage {
			s.offerFrame(sess, data)
			continue
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg bridgeMsg
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "ready":
			s.onBridgeReady(sess, cleanText(msg.Title, 300), cleanURL(msg.URL), msg.CanBack, msg.CanForward)
		case "nav":
			s.onBridgeNav(sess, cleanText(msg.Title, 300), cleanURL(msg.URL), msg.CanBack, msg.CanForward)
		case "title":
			s.onBridgeTitle(sess, cleanText(msg.Title, 300))
		case "failed":
			s.onBridgeProblem(sess, "failed", cleanText(msg.Error, 200))
		case "closed":
			s.onBridgeProblem(sess, "closed", cleanText(msg.Error, 200))
		case "reclaimed":
			sess.signalReclaimed()
		}
	}
}

func cleanText(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// cleanURL trims control characters and bounds the address shown in the
// viewer's address bar. It is never written to the log.
func cleanURL(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	runes := []rune(s)
	if len(runes) > 2048 {
		s = string(runes[:2048])
	}
	return s
}

func (s *Service) onBridgeReady(sess *session, title, pageURL string, canBack, canForward bool) {
	s.mu.Lock()
	if s.session != sess || sess.ready {
		s.mu.Unlock()
		return
	}
	sess.ready = true
	sess.title = title
	sess.url = pageURL
	sess.canBack = canBack
	sess.canForward = canForward
	if sess.readyTimer != nil {
		sess.readyTimer.Stop()
	}
	v := sess.viewer
	s.mu.Unlock()
	if v != nil {
		v.sendJSON(map[string]any{"type": "state", "title": title, "url": pageURL, "canBack": canBack, "canForward": canForward})
	}
	s.logf("遠端控制：分頁已就緒（Space %s 的 %s），等待使用者按「開始遠端控制」", sess.space, sess.page)
}

func (s *Service) onBridgeTitle(sess *session, title string) {
	s.mu.Lock()
	if s.session != sess {
		s.mu.Unlock()
		return
	}
	sess.title = title
	v := sess.viewer
	pageURL := sess.url
	canBack := sess.canBack
	canForward := sess.canForward
	s.mu.Unlock()
	if v != nil {
		v.sendJSON(map[string]any{"type": "state", "title": title, "url": pageURL, "canBack": canBack, "canForward": canForward})
	}
}

// onBridgeNav relays the page's current URL and history position to the
// viewer's custom address bar / back / forward buttons. URL and title are only
// sent to the paired viewer, never logged.
func (s *Service) onBridgeNav(sess *session, title, pageURL string, canBack, canForward bool) {
	s.mu.Lock()
	if s.session != sess {
		s.mu.Unlock()
		return
	}
	sess.title = title
	sess.url = pageURL
	sess.canBack = canBack
	sess.canForward = canForward
	v := sess.viewer
	s.mu.Unlock()
	if v != nil {
		v.sendJSON(map[string]any{"type": "nav", "title": title, "url": pageURL, "canBack": canBack, "canForward": canForward})
	}
}

func (s *Service) onBridgeProblem(sess *session, kind, detail string) {
	s.mu.Lock()
	current := s.session == sess
	var v *viewerConn
	if current {
		s.session = nil
		if sess.readyTimer != nil {
			sess.readyTimer.Stop()
		}
		v = sess.viewer
		sess.viewer = nil
		if kind == "failed" {
			msg := "提交的分頁無法準備遠端控制"
			if detail != "" {
				msg += "：" + detail
			}
			s.lastError = cleanText(msg, 240)
		}
	}
	s.mu.Unlock()
	if !current {
		return
	}
	if v != nil {
		msg := "分頁已關閉或 Space 已結束，遠端控制已停止。"
		if kind == "failed" {
			msg = "遠端控制無法開始，請回到對話請 AI 重新提交分頁。"
		}
		v.sendEnded(endedMessage(kind, msg))
		v.close()
	}
	if kind == "failed" {
		s.logf("遠端控制：分頁橋接失敗（%s）", detail)
	} else {
		s.logf("遠端控制：分頁已關閉或 Space 已結束，已清除待接管狀態")
	}
}

func (s *Service) bridgeDetached(sess *session, bc *bridgeConn) {
	s.mu.Lock()
	if sess.bridge == bc {
		sess.bridge = nil
	}
	current := s.session == sess
	var v *viewerConn
	if current {
		s.session = nil
		if sess.readyTimer != nil {
			sess.readyTimer.Stop()
		}
		v = sess.viewer
		sess.viewer = nil
	}
	s.mu.Unlock()
	if v != nil {
		v.sendEnded(endedMessage("closed", "遠端控制連線已中斷。"))
		v.close()
	}
	if current {
		s.logf("遠端控制：橋接已結束，待接管狀態已清除")
	}
	sess.signalDone()
}

func (s *Service) offerFrame(sess *session, frame []byte) {
	if len(frame) == 0 {
		return
	}
	s.mu.Lock()
	current := s.session == sess
	v := sess.viewer
	s.mu.Unlock()
	if !current || v == nil {
		return
	}
	v.offer(frame)
}

// ---------- AI (CLI) endpoints ----------

type submitRequest struct {
	Space string `json:"space"`
	Page  string `json:"page"`
}

type submitResponse struct {
	OK         bool   `json:"ok"`
	Message    string `json:"message"`
	BridgePath string `json:"bridgePath,omitempty"`
}

func (s *Service) handleCLISubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.cliAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "本機控制權杖無效")
		return
	}
	var req submitRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "請求格式錯誤")
		return
	}
	req.Space = strings.TrimSpace(req.Space)
	req.Page = strings.TrimSpace(req.Page)
	if !spaceRe.MatchString(req.Space) {
		writeErr(w, http.StatusBadRequest, "Space 只能是英數字、底線、連字號、點或空格，長度 1～128")
		return
	}
	if !pageRe.MatchString(req.Page) {
		writeErr(w, http.StatusBadRequest, "分頁標籤格式應為 p1、p2…")
		return
	}

	s.mu.Lock()
	resetting := s.resetting
	s.mu.Unlock()
	if resetting {
		writeErr(w, http.StatusConflict, "正在重新調整遠端畫面，請稍候再提交分頁")
		return
	}

	_, scriptPath, err := s.submitSession(req.Space, req.Page)
	if err != nil {
		switch {
		case errors.Is(err, errServiceClosed):
			writeErr(w, http.StatusServiceUnavailable, "遠端控制服務已停止")
		case errors.Is(err, errGatewayNotReady):
			writeErr(w, http.StatusServiceUnavailable, "本機閘道尚未就緒")
		default:
			writeErr(w, http.StatusInternalServerError, "無法準備遠端控制橋接")
		}
		return
	}
	s.logf("遠端控制：AI 已提交 Space %s 的 %s 分頁", req.Space, req.Page)
	writeJSON(w, http.StatusOK, submitResponse{
		OK:         true,
		Message:    fmt.Sprintf("已提交 Space %s 的 %s 分頁，等待遠端畫面連線。", req.Space, req.Page),
		BridgePath: scriptPath,
	})
}

var (
	errServiceClosed   = errors.New("遠端控制服務已停止")
	errGatewayNotReady = errors.New("本機閘道尚未就緒")
)

// submitSession registers the single pending session for space/page, writes
// its bridge script and retires any older session. It returns the new session
// and the script path so the caller (CLI or the browser reset flow) can launch
// the bridge.
func (s *Service) submitSession(space, page string) (*session, string, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, "", errServiceClosed
	}
	base := s.baseURL
	old := s.session
	s.mu.Unlock()
	if base == "" {
		return nil, "", errGatewayNotReady
	}

	bridgeTicket := randomToken(24)
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/__voice/remote/bridge?ticket=" + bridgeTicket
	scriptPath, err := s.writeBridgeScript(bridgeTicket, wsURL, space, page)
	if err != nil {
		s.logf("遠端控制：寫入橋接腳本失敗：%v", err)
		return nil, "", errors.New("無法準備遠端控制橋接")
	}
	now := s.opts.Now()
	next := &session{
		space:        space,
		page:         page,
		bridgeTicket: bridgeTicket,
		createdAt:    now,
		reclaimedCh:  make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	next.readyTimer = time.AfterFunc(ReadyTimeout, func() { s.readyTimeout(next) })

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		next.readyTimer.Stop()
		return nil, "", errServiceClosed
	}
	s.session = next
	s.lastError = ""
	s.mu.Unlock()

	if old != nil {
		s.retire(old, "replaced", "AI 已改交另一個分頁，這次遠端控制已結束。")
	}
	return next, scriptPath, nil
}

func (s *Service) readyTimeout(sess *session) {
	s.mu.Lock()
	if s.session != sess || sess.ready {
		s.mu.Unlock()
		return
	}
	s.session = nil
	s.lastError = "AI 提交的分頁尚未完成準備（逾時），請回到對話請 AI 重新提交。"
	v := sess.viewer
	sess.viewer = nil
	b := sess.bridge
	s.mu.Unlock()
	if v != nil {
		v.sendEnded(endedMessage("closed", "遠端控制準備逾時，請回到對話請 AI 重新提交分頁。"))
		v.close()
	}
	if b != nil {
		_ = b.writeJSON(map[string]any{"type": "reclaim"})
	}
	s.logf("遠端控制：等待分頁橋接逾時，已清除待接管狀態")
}

// retire ends an old session that is being replaced by a newer submission.
func (s *Service) retire(sess *session, reason, message string) {
	if sess == nil {
		return
	}
	if sess.readyTimer != nil {
		sess.readyTimer.Stop()
	}
	s.mu.Lock()
	v := sess.viewer
	sess.viewer = nil
	b := sess.bridge
	s.mu.Unlock()
	if v != nil {
		v.sendEnded(endedMessage(reason, message))
		v.close()
	}
	if b != nil {
		_ = b.writeJSON(map[string]any{"type": "reclaim"})
	}
}

func (s *Service) handleCLIStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.cliAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "本機控制權杖無效")
		return
	}
	s.mu.Lock()
	hasSession := s.session != nil
	bridge := s.session != nil && s.session.bridge != nil
	ready := s.session != nil && s.session.ready
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"submitted": hasSession, "bridge": bridge, "ready": ready})
}

func (s *Service) handleCLIReclaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "不支援的請求方法")
		return
	}
	if !s.cliAuthorized(r) {
		writeErr(w, http.StatusUnauthorized, "本機控制權杖無效")
		return
	}
	sess := s.reclaimCurrent("reclaimed", "AI 已收回分頁，遠端控制已結束。")
	if sess == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "目前沒有待接管的分頁。"})
		return
	}
	s.logf("遠端控制：AI 已收回 Space %s 的 %s 分頁，已恢復 AI 操作畫面", sess.space, sess.page)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已收回分頁，畫面已還原給 AI。"})
}

// reclaimCurrent clears the pending session, tells the viewer why it ended,
// asks the bridge to restore the page and waits briefly for the bridge to
// acknowledge. It returns the session that was reclaimed, if any.
func (s *Service) reclaimCurrent(reason, message string) *session {
	s.mu.Lock()
	sess := s.session
	s.session = nil
	s.lastError = ""
	var v *viewerConn
	var b *bridgeConn
	if sess != nil {
		if sess.readyTimer != nil {
			sess.readyTimer.Stop()
		}
		v = sess.viewer
		sess.viewer = nil
		b = sess.bridge
	}
	s.mu.Unlock()
	if sess == nil {
		return nil
	}
	if v != nil {
		v.sendEnded(endedMessage(reason, message))
		v.close()
	}
	if b != nil {
		_ = b.writeJSON(map[string]any{"type": "reclaim"})
		select {
		case <-sess.reclaimedCh:
		case <-sess.doneCh:
		case <-time.After(reclaimWait):
		}
	}
	return sess
}
