package recovery

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const (
	// CodeTTL is how long a Discord-delivered verification code stays valid.
	// It matches the default lifetime of an OpenCode pairing link.
	CodeTTL = 5 * time.Minute
	// MaxCodeAttempts is how many wrong codes a single code challenge tolerates.
	MaxCodeAttempts = 5
	// SendCooldown is the host-wide minimum wait between two send attempts,
	// regardless of visitor IP. It starts when a send is attempted and counts
	// both successful and failed attempts.
	SendCooldown = 60 * time.Second
	// SliderTTL is how long one host-generated slider challenge stays valid.
	SliderTTL = 2 * time.Minute
	// SendTokenTTL is how long a slider pass may be redeemed for one send.
	SendTokenTTL = 2 * time.Minute
	// SliderScale is the coordinate range of the slider travel (0..1000).
	SliderScale = 1000

	sliderTolerance = 30
	targetMin       = 120
	targetMax       = 880
	maxChallenges   = 512
)

// Options configures the recovery service. Pair returns a fresh one-time
// OpenCode pairing URL (and its lifetime in seconds); Session reports
// whether the browser request already has a valid OpenCode session.
type Options struct {
	Path       string
	AdsDir     string
	Logf       func(format string, args ...any)
	Pair       func(ctx context.Context) (url string, expiresIn int, err error)
	Session    func(r *http.Request) bool
	HTTPClient *http.Client
	Now        func() time.Time
}

type sliderChallenge struct {
	target  int
	expires time.Time
}

type sendToken struct {
	expires time.Time
}

type codeChallenge struct {
	code     string
	expires  time.Time
	attempts int
}

// Service holds the in-memory recovery challenges, one-time tokens and the
// host-wide send cooldown.
type Service struct {
	opts Options

	// sendMu serializes send attempts so concurrent requests cannot both pass
	// the host-wide cooldown check.
	sendMu   sync.Mutex
	lastSend time.Time

	mu         sync.Mutex
	lastTarget int
	sliders    map[string]*sliderChallenge
	tokens     map[string]*sendToken
	codes      map[string]*codeChallenge
}

// New creates a recovery service.
func New(opts Options) *Service {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if opts.AdsDir == "" && filepath.Base(filepath.Dir(opts.Path)) == "config" {
		opts.AdsDir = AdDir(filepath.Dir(filepath.Dir(opts.Path)))
	}
	return &Service{
		opts:    opts,
		sliders: make(map[string]*sliderChallenge),
		tokens:  make(map[string]*sendToken),
		codes:   make(map[string]*codeChallenge),
	}
}

// Handler serves the /__recovery/* endpoints.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

type statusResponse struct {
	Enabled bool `json:"enabled"`
	Paired  bool `json:"paired"`
}

type adEntry struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	DPR    string `json:"dpr"`
}

type challengeResponse struct {
	ChallengeID string    `json:"challengeId"`
	Target      int       `json:"target"`
	Scale       int       `json:"scale"`
	ExpiresIn   int       `json:"expiresIn"`
	Ads         []adEntry `json:"ads"`
}

type sliderRequest struct {
	ChallengeID string `json:"challengeId"`
	Position    int    `json:"position"`
}

type sliderResponse struct {
	Passed         bool   `json:"passed"`
	Target         int    `json:"target,omitempty"`
	ExpiresIn      int    `json:"expiresIn,omitempty"`
	Token          string `json:"token,omitempty"`
	TokenExpiresIn int    `json:"tokenExpiresIn,omitempty"`
}

type sendRequest struct {
	Token string `json:"token"`
}

type sendResponse struct {
	ChallengeID string `json:"challengeId"`
	ExpiresIn   int    `json:"expiresIn"`
	ResendAfter int    `json:"resendAfter"`
}

type verifyRequest struct {
	ChallengeID string `json:"challengeId"`
	Code        string `json:"code"`
}

type verifyResponse struct {
	URL       string `json:"url"`
	ExpiresIn int    `json:"expiresIn"`
	QR        string `json:"qr,omitempty"`
}

// makeQRDataURL renders the one-time pairing link as a same-origin PNG data
// URL so the browser can show a scannable QR code without any external
// script, image or API call. The link itself is never logged.
func makeQRDataURL(link string) string {
	code, err := qrcode.New(link, qrcode.Medium)
	if err != nil {
		return ""
	}
	pngBytes, err := code.PNG(1024)
	if err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
}

type errorResponse struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Error: message})
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/__recovery/status":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleStatus(w, r)
	case r.URL.Path == "/__recovery/challenge":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleChallenge(w, r)
	case r.URL.Path == "/__recovery/slider":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleSlider(w, r)
	case r.URL.Path == "/__recovery/send":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleSend(w, r)
	case r.URL.Path == "/__recovery/verify":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleVerify(w, r)
	case strings.HasPrefix(r.URL.Path, "/__recovery/ad/"):
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "不支援的請求方法")
			return
		}
		s.handleAd(w, r)
	default:
		writeError(w, http.StatusNotFound, "找不到此功能")
	}
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := LoadFile(s.opts.Path)
	if err != nil {
		writeJSON(w, http.StatusOK, statusResponse{})
		return
	}
	if !settings.Active() {
		writeJSON(w, http.StatusOK, statusResponse{})
		return
	}
	paired := false
	if s.opts.Session != nil {
		paired = s.opts.Session(r)
	}
	writeJSON(w, http.StatusOK, statusResponse{Enabled: true, Paired: paired})
}

func (s *Service) handleAd(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/__recovery/ad/")
	data, ok := ReadAd(s.opts.AdsDir, name)
	if !ok {
		writeError(w, http.StatusNotFound, "找不到廣告圖")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Service) adEntries() []adEntry {
	names := AvailableAds(s.opts.AdsDir)
	out := make([]adEntry, 0, len(names))
	for _, name := range names {
		spec, ok := AdSpecByName(name)
		if !ok {
			continue
		}
		out = append(out, adEntry{
			Name:   spec.Name,
			URL:    "/__recovery/ad/" + spec.Name,
			Width:  spec.Width,
			Height: spec.Height,
			DPR:    spec.DPR,
		})
	}
	return out
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func randomTarget(prev int) (int, error) {
	span := int64(targetMax - targetMin + 1)
	for i := 0; i < 100; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(span))
		if err != nil {
			return 0, err
		}
		t := targetMin + int(n.Int64())
		if absInt(t-prev) >= 80 {
			return t, nil
		}
	}
	fallback := targetMin + ((prev - targetMin + 160) % int(span))
	if fallback == prev {
		fallback = targetMin
	}
	return fallback, nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (s *Service) pruneLocked(now time.Time) {
	for id, ch := range s.sliders {
		if !now.Before(ch.expires) {
			delete(s.sliders, id)
		}
	}
	for id, tok := range s.tokens {
		if !now.Before(tok.expires) {
			delete(s.tokens, id)
		}
	}
	for id, ch := range s.codes {
		if !now.Before(ch.expires) {
			delete(s.codes, id)
		}
	}
}

func (s *Service) loadActiveSettings(w http.ResponseWriter) (Settings, bool) {
	settings, err := LoadFile(s.opts.Path)
	if err != nil {
		s.opts.Logf("驗證碼配對：讀取設定失敗（%v）", err)
		writeError(w, http.StatusInternalServerError, "讀取設定失敗，請稍後再試")
		return Settings{}, false
	}
	if !settings.Active() {
		writeError(w, http.StatusForbidden, "驗證碼配對功能尚未啟用")
		return Settings{}, false
	}
	return settings, true
}

func (s *Service) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.loadActiveSettings(w); !ok {
		return
	}
	now := s.opts.Now()
	s.mu.Lock()
	s.pruneLocked(now)
	if len(s.sliders) >= maxChallenges || len(s.tokens) >= maxChallenges {
		s.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, "系統忙碌，請稍後再試")
		return
	}
	target, err := randomTarget(s.lastTarget)
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, "系統忙碌，請稍後再試")
		return
	}
	id, err := randomID()
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, "系統忙碌，請稍後再試")
		return
	}
	s.lastTarget = target
	s.sliders[id] = &sliderChallenge{target: target, expires: now.Add(SliderTTL)}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, challengeResponse{
		ChallengeID: id,
		Target:      target,
		Scale:       SliderScale,
		ExpiresIn:   int(SliderTTL / time.Second),
		Ads:         s.adEntries(),
	})
}

func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

func (s *Service) handleSlider(w http.ResponseWriter, r *http.Request) {
	var req sliderRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "輸入內容無效")
		return
	}
	if _, ok := s.loadActiveSettings(w); !ok {
		return
	}
	id := strings.TrimSpace(req.ChallengeID)
	if id == "" {
		writeError(w, http.StatusBadRequest, "請先重新載入驗證滑桿")
		return
	}
	if req.Position < 0 || req.Position > SliderScale {
		writeError(w, http.StatusBadRequest, "輸入內容無效")
		return
	}
	now := s.opts.Now()
	s.mu.Lock()
	if expired := s.sliders[id]; expired != nil && !now.Before(expired.expires) {
		delete(s.sliders, id)
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證已逾時，請重新操作")
		return
	}
	s.pruneLocked(now)
	ch := s.sliders[id]
	if ch == nil {
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證已失效，請重新操作")
		return
	}
	if absInt(req.Position-ch.target) <= sliderTolerance {
		delete(s.sliders, id)
		tok, err := randomID()
		if err != nil {
			s.mu.Unlock()
			writeError(w, http.StatusInternalServerError, "無法產生驗證資訊，請稍後再試")
			return
		}
		s.tokens[tok] = &sendToken{expires: now.Add(SendTokenTTL)}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, sliderResponse{
			Passed:         true,
			Token:          tok,
			TokenExpiresIn: int(SendTokenTTL / time.Second),
		})
		return
	}
	// Missed the target: reroll the target on the same challenge and allow
	// another drag until the challenge expires.
	nextTarget, err := randomTarget(ch.target)
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, "系統忙碌，請稍後再試")
		return
	}
	ch.target = nextTarget
	s.lastTarget = nextTarget
	remaining := ceilSeconds(ch.expires.Sub(now))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, sliderResponse{
		Passed:    false,
		Target:    nextTarget,
		ExpiresIn: remaining,
	})
}

func (s *Service) handleSend(w http.ResponseWriter, r *http.Request) {
	var req sendRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "輸入內容無效")
		return
	}
	settings, ok := s.loadActiveSettings(w)
	if !ok {
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		writeError(w, http.StatusBadRequest, "請先完成滑桿驗證")
		return
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	now := s.opts.Now()

	s.mu.Lock()
	if tok := s.tokens[token]; tok != nil && !now.Before(tok.expires) {
		delete(s.tokens, token)
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證已逾時，請重新完成滑桿驗證")
		return
	}
	s.pruneLocked(now)
	if s.tokens[token] == nil {
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證已失效，請重新完成滑桿驗證")
		return
	}
	if !s.lastSend.IsZero() {
		if elapsed := now.Sub(s.lastSend); elapsed < SendCooldown {
			wait := ceilSeconds(SendCooldown - elapsed)
			if wait < 1 {
				wait = 1
			}
			s.mu.Unlock()
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("請等待 %d 秒後再重新發送驗證碼", wait))
			return
		}
	}
	// One-time token: consume it and start the host-wide cooldown at the send
	// attempt, so a later Discord failure still counts toward the cooldown.
	delete(s.tokens, token)
	s.lastSend = now
	s.mu.Unlock()

	tokenID, code, err := newChallengeSecrets()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "無法產生驗證碼，請稍後再試")
		return
	}
	if err := s.sendDiscordCode(r.Context(), settings.WebhookURL, code); err != nil {
		s.opts.Logf("驗證碼配對：發送 Discord 訊息失敗（%v）", err)
		writeError(w, http.StatusBadGateway, "無法發送驗證碼到 Discord，請確認 Webhook 設定後再試")
		return
	}

	doneAt := s.opts.Now()
	s.mu.Lock()
	s.pruneLocked(doneAt)
	s.codes = make(map[string]*codeChallenge)
	s.codes[tokenID] = &codeChallenge{code: code, expires: doneAt.Add(CodeTTL)}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, sendResponse{
		ChallengeID: tokenID,
		ExpiresIn:   int(CodeTTL / time.Second),
		ResendAfter: int(SendCooldown / time.Second),
	})
}

func (s *Service) handleVerify(w http.ResponseWriter, r *http.Request) {
	var req verifyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "輸入內容無效")
		return
	}
	if _, ok := s.loadActiveSettings(w); !ok {
		return
	}
	id := strings.TrimSpace(req.ChallengeID)
	if id == "" {
		writeError(w, http.StatusBadRequest, "請先發送驗證碼")
		return
	}
	code := strings.TrimSpace(req.Code)
	if len(code) != 6 || !isAllDigits(code) {
		writeError(w, http.StatusBadRequest, "請輸入 6 位數驗證碼")
		return
	}

	now := s.opts.Now()
	s.mu.Lock()
	// Distinguish a genuinely expired code from an unknown/consumed one before
	// pruneLocked drops it.
	if expired := s.codes[id]; expired != nil && !now.Before(expired.expires) {
		delete(s.codes, id)
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證碼已過期，請重新發送驗證碼")
		return
	}
	s.pruneLocked(now)
	ch := s.codes[id]
	if ch == nil {
		s.mu.Unlock()
		writeError(w, http.StatusGone, "驗證碼已失效，請重新發送驗證碼")
		return
	}
	if subtle.ConstantTimeCompare([]byte(ch.code), []byte(code)) != 1 {
		ch.attempts++
		if ch.attempts >= MaxCodeAttempts {
			delete(s.codes, id)
			s.mu.Unlock()
			writeError(w, http.StatusTooManyRequests, "驗證碼錯誤次數過多，請重新發送驗證碼")
			return
		}
		left := MaxCodeAttempts - ch.attempts
		s.mu.Unlock()
		writeError(w, http.StatusUnauthorized, fmt.Sprintf("驗證碼不正確（還可嘗試 %d 次）", left))
		return
	}
	// Consume the code challenge before asking OpenCode so a code can never be
	// verified twice, even if the pairing callback fails or times out.
	delete(s.codes, id)
	s.mu.Unlock()

	if s.opts.Pair == nil {
		writeError(w, http.StatusServiceUnavailable, "無法向 OpenCode 取得配對連結，請確認 OpenCode 已啟動後重新發送驗證碼")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	link, expiresIn, err := s.opts.Pair(ctx)
	if err != nil {
		s.opts.Logf("驗證碼配對：取得 OpenCode 配對連結失敗（%v）", err)
		writeError(w, http.StatusBadGateway, "無法向 OpenCode 取得配對連結，請確認 OpenCode 已啟動後重新發送驗證碼")
		return
	}
	if expiresIn <= 0 {
		expiresIn = int(CodeTTL / time.Second)
	}
	writeJSON(w, http.StatusOK, verifyResponse{URL: link, ExpiresIn: expiresIn, QR: makeQRDataURL(link)})
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func newChallengeSecrets() (token, code string, err error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return "", "", err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", "", err
	}
	code = fmt.Sprintf("%06d", n.Int64())
	return base64.RawURLEncoding.EncodeToString(tok), code, nil
}

type discordPayload struct {
	Content         string                `json:"content"`
	AllowedMentions discordAllowedMention `json:"allowed_mentions"`
}

type discordAllowedMention struct {
	Parse []string `json:"parse"`
}

func (s *Service) sendDiscordCode(ctx context.Context, webhookURL, code string) error {
	message := fmt.Sprintf("YehOpenCodeVoice 配對驗證碼：%s（5 分鐘內有效，請勿提供他人）", code)
	payload := discordPayload{
		Content:         message,
		AllowedMentions: discordAllowedMention{Parse: []string{}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("無法建立 Discord 訊息")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, strings.NewReader(string(body)))
	if err != nil {
		return errors.New("Webhook URL 無效")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "YehOpenCodeVoice")
	resp, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("Discord 連線逾時")
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return errors.New("Discord 連線逾時")
		}
		return errors.New("無法連線到 Discord")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return errors.New("Discord 暫時限制發送，請稍後再試")
	}
	return errors.New("Discord 回應 HTTP " + strconv.Itoa(resp.StatusCode))
}
