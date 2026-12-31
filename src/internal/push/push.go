// Package push implements Web Push notifications for the YehOpenCodeVoice
// PWA: persistent VAPID keys and browser subscriptions, the authenticated
// /__voice/push/* endpoints, and a watcher that turns OpenCode's execution
// events ("work finished") into push notifications.
package push

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"yehopencodevoice/internal/opencode"
	"yehopencodevoice/internal/webpush"
)

const (
	maxSubscriptions = 20
	requestLimit     = 16 << 10 // 16 KiB is plenty for a PushSubscription

	DefaultQuota = 10
	MinQuota     = 1
	MaxQuota     = 100

	quotaExpiry       = 12 * time.Hour
	disabledRetention = 30 * 24 * time.Hour
	maxDisabled       = 200

	// pushTTLSeconds shortens Web Push TTL from 24h to 12h so a notification
	// queued by a push service cannot arrive after the automatic 12h stop.
	pushTTLSeconds = 12 * 3600

	// foregroundTTL is how long a visible page's heartbeat keeps automatic
	// notifications suppressed for that device. The page reports every 60s
	// while visible, so one missed beat still leaves margin; a hidden report
	// clears the entry immediately.
	foregroundTTL = 90 * time.Second

	// Notification wording. The title is always just the product name so the
	// notification stays short and recognisable; test notifications carry no
	// emoji so they cannot be mistaken for a real event.
	notifyTitle         = "OpenCode"
	notifyBodyCompleted = "✅ 任務完成"
	notifyBodyFailed    = "❌ 執行失敗"
	notifyBodyQuestion  = "💬 請回答問題"
	notifyBodyTest      = "測試通知"
)

// notificationEventTypes are the OpenCode event-stream types the watcher
// subscribes to: work finished (success/failure) and prompts that need the
// user's answer (a question form or a tool permission request).
var notificationEventTypes = []string{
	"session.execution.succeeded",
	"session.execution.failed",
	"form.created",
	"permission.asked",
}

// ValidQuota reports whether n is an allowed per-device push quota.
func ValidQuota(n int) bool { return n >= MinQuota && n <= MaxQuota }

// StoredSubscription is a browser push subscription plus bookkeeping.
type StoredSubscription struct {
	webpush.Subscription
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
	UserAgent string    `json:"userAgent,omitempty"`
	// Origin is the public web origin the PWA was served from when it
	// subscribed (e.g. https://site.example.opentunnel.xyz). Apple endpoints
	// receive Declarative Web Push, whose "navigate" URL must be absolute.
	Origin string `json:"origin,omitempty"`
	// ReceiptKey lets the service worker report back whether a push actually
	// reached the device and produced a visible notification. It is random
	// per subscription and is only ever sent inside the encrypted payload.
	ReceiptKey string `json:"receiptKey,omitempty"`
	// Used counts automatic notifications (completed / failed / question)
	// successfully sent in the current quota cycle. ExhaustedAt is set when Used reaches the
	// configured quota and cleared when the page heartbeat or a notification
	// click refills it. If ExhaustedAt stays for 12 hours the host removes
	// the subscription and keeps a DisabledSubscription record.
	Used        int       `json:"used,omitempty"`
	ExhaustedAt time.Time `json:"exhaustedAt,omitzero"`
}

// DisabledSubscription records a subscription removed because its push quota
// stayed exhausted for 12 hours. Only a hash and the endpoint tail are kept,
// never the full capability endpoint.
type DisabledSubscription struct {
	EndpointHash string    `json:"endpointHash"`
	EndpointTail string    `json:"endpointTail"`
	Reason       string    `json:"reason"`
	DisabledAt   time.Time `json:"disabledAt"`
}

// Notification is the JSON payload delivered to the service worker.
type Notification struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	URL       string `json:"url,omitempty"`
	Tag       string `json:"tag,omitempty"`
	Kind      string `json:"kind,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
	Rid       string `json:"rid,omitempty"`
}

// Status is the public (authenticated) push state shown in the panel.
type Status struct {
	VAPIDPublicKey   string `json:"vapidPublicKey"`
	Subscriptions    int    `json:"subscriptions"`
	PushQuota        int    `json:"pushQuota"`
	Watching         bool   `json:"watching"`
	LastEventType    string `json:"lastEventType,omitempty"`
	LastEventAt      string `json:"lastEventAt,omitempty"`
	LastNotifyAt     string `json:"lastNotifyAt,omitempty"`
	LastNotifyTitle  string `json:"lastNotifyTitle,omitempty"`
	LastError        string `json:"lastError,omitempty"`
	LastReceiptAt    string `json:"lastReceiptAt,omitempty"`
	LastReceiptOK    bool   `json:"lastReceiptOk"`
	LastReceiptTag   string `json:"lastReceiptTag,omitempty"`
	LastReceiptError string `json:"lastReceiptError,omitempty"`
	ReceiptCount     int    `json:"receiptCount"`
}

// SendResult summarises one test/broadcast attempt.
type SendResult struct {
	OK     bool   `json:"ok"`
	Sent   int    `json:"sent"`
	Failed int    `json:"failed"`
	Gone   int    `json:"gone"`
	Count  int    `json:"count"`
	Error  string `json:"error,omitempty"`
}

type watcherState struct {
	Watching         bool
	LastEventType    string
	LastEventAt      time.Time
	LastNotifyAt     time.Time
	LastNotifyTitle  string
	LastError        string
	LastReceiptAt    time.Time
	LastReceiptOK    bool
	LastReceiptTag   string
	LastReceiptError string
	ReceiptCount     int
}

// Service owns the VAPID key, the subscription store and the notifier.
type Service struct {
	dir    string
	vapid  *webpush.VAPID
	client *webpush.Client
	logf   func(format string, args ...any)

	authFn func(*http.Request) bool

	quota    int
	mu       sync.Mutex
	subs     []StoredSubscription
	disabled []DisabledSubscription
	// presence maps an active subscription endpoint to the time of its most
	// recent visible-page heartbeat. It is intentionally memory-only: after a
	// host restart no device is treated as foreground until its page reports,
	// so notifications fail safe (sent) rather than silently disappearing.
	presence    map[string]time.Time
	watch       watcherState
	dedup       map[string]time.Time
	topSessions map[string]bool
	inflight    map[string]bool
}

type vapidFile struct {
	PrivateKey string `json:"privateKey"`
	PublicKey  string `json:"publicKey,omitempty"`
	Subject    string `json:"subject"`
}

// New loads (or creates) the VAPID key and subscriptions stored in dir with
// the default push quota. The caller is expected to pass a directory inside
// the app's data folder, e.g. <root>/data/push.
func New(dir string, logf func(format string, args ...any)) (*Service, error) {
	return NewWithQuota(dir, DefaultQuota, logf)
}

// NewWithQuota is New with an explicit per-device quota (1..100; invalid
// values fall back to DefaultQuota). Startup reconciliation and the initial
// 12-hour expiry scan run here with the final quota.
func NewWithQuota(dir string, quota int, logf func(format string, args ...any)) (*Service, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("push: 未設定資料目錄")
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if !ValidQuota(quota) {
		quota = DefaultQuota
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("push: 建立 %s 失敗：%w", dir, err)
	}
	s := &Service{
		dir:         dir,
		quota:       quota,
		client:      webpush.NewClient(),
		logf:        logf,
		presence:    map[string]time.Time{},
		dedup:       map[string]time.Time{},
		topSessions: map[string]bool{},
		inflight:    map[string]bool{},
	}
	s.client.TTL = pushTTLSeconds
	if err := s.loadOrCreateVAPID(); err != nil {
		return nil, err
	}
	if err := s.loadSubs(); err != nil {
		// A damaged subscription file must not stop the engine; start empty.
		s.logf("推播：讀取訂閱檔失敗（%v），先以空清單啟動", err)
	}
	if err := s.loadDisabled(); err != nil {
		s.logf("推播：讀取停用紀錄失敗（%v），先以空清單啟動", err)
	}
	now := time.Now()
	s.mu.Lock()
	var logs []string
	var subsChanged, disabledChanged bool
	logs = append(logs, s.reconcileQuotaLocked(now, &subsChanged)...)
	logs = append(logs, s.expireQuotaLocked(now, &subsChanged, &disabledChanged)...)
	if s.pruneDisabledLocked(now) {
		disabledChanged = true
	}
	if subsChanged {
		if err := s.saveSubsLocked(); err != nil {
			s.logf("推播：寫回訂閱檔失敗：%v", err)
		}
	}
	if disabledChanged {
		if err := s.saveDisabledLocked(); err != nil {
			s.logf("推播：寫回停用紀錄失敗：%v", err)
		}
	}
	s.mu.Unlock()
	for _, line := range logs {
		s.logf("%s", line)
	}
	return s, nil
}

// SetAuth installs the authorization callback used by the HTTP handler. The
// engine wires it to "does OpenCode accept this request's session cookie?" so
// random visitors of the public tunnel cannot register for notifications.
func (s *Service) SetAuth(fn func(*http.Request) bool) { s.authFn = fn }

// VAPIDPublicKey returns the applicationServerKey browsers must subscribe with.
func (s *Service) VAPIDPublicKey() string { return s.vapid.PublicKey }

// Dir returns the directory where VAPID keys and subscriptions live.
func (s *Service) Dir() string { return s.dir }

func (s *Service) vapidPath() string    { return filepath.Join(s.dir, "vapid.json") }
func (s *Service) subsPath() string     { return filepath.Join(s.dir, "subscriptions.json") }
func (s *Service) disabledPath() string { return filepath.Join(s.dir, "disabled.json") }

func (s *Service) loadOrCreateVAPID() error {
	data, err := os.ReadFile(s.vapidPath())
	if err == nil {
		var vf vapidFile
		if jerr := json.Unmarshal(data, &vf); jerr == nil {
			raw, derr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(vf.PrivateKey))
			if derr == nil {
				if v, lerr := webpush.LoadVAPID(raw, vf.Subject); lerr == nil {
					s.vapid = v
					return nil
				}
			}
		}
		s.logf("推播：VAPID 金鑰檔無效，重新產生（既有的推播訂閱需重新啟用）")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("push: 讀取 VAPID 金鑰失敗：%w", err)
	}
	v, err := webpush.GenerateVAPID("")
	if err != nil {
		return err
	}
	s.vapid = v
	vf := vapidFile{
		PrivateKey: base64.RawURLEncoding.EncodeToString(v.PrivateKeyRaw()),
		PublicKey:  v.PublicKey,
		Subject:    v.Subject,
	}
	out, _ := json.MarshalIndent(vf, "", "  ")
	out = append(out, '\n')
	if err := writeFileAtomic(s.vapidPath(), out, 0o600); err != nil {
		return fmt.Errorf("push: 寫入 VAPID 金鑰失敗：%w", err)
	}
	return nil
}

func (s *Service) loadSubs() error {
	data, err := os.ReadFile(s.subsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var stored []StoredSubscription
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	valid := make([]StoredSubscription, 0, len(stored))
	for _, sub := range stored {
		if webpush.ValidateSubscription(sub.Subscription) == nil {
			valid = append(valid, sub)
		}
	}
	s.subs = valid
	return nil
}

func (s *Service) saveSubsLocked() error {
	data, err := json.MarshalIndent(s.subs, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(s.subsPath(), data, 0o600)
}

func (s *Service) loadDisabled() error {
	data, err := os.ReadFile(s.disabledPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var stored []DisabledSubscription
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	valid := make([]DisabledSubscription, 0, len(stored))
	for _, d := range stored {
		if strings.TrimSpace(d.EndpointHash) != "" {
			valid = append(valid, d)
		}
	}
	s.disabled = valid
	return nil
}

func (s *Service) saveDisabledLocked() error {
	data, err := json.MarshalIndent(s.disabled, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(s.disabledPath(), data, 0o600)
}

func endpointHash(endpoint string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(endpoint)))
	return hex.EncodeToString(sum[:])
}

func (s *Service) findSubIndexLocked(endpoint string) int {
	endpoint = strings.TrimSpace(endpoint)
	for i := range s.subs {
		if s.subs[i].Endpoint == endpoint {
			return i
		}
	}
	return -1
}

func (s *Service) findDisabledIndexLocked(endpoint string) int {
	h := endpointHash(endpoint)
	for i := range s.disabled {
		if s.disabled[i].EndpointHash == h {
			return i
		}
	}
	return -1
}

func (s *Service) addDisabledLocked(endpoint, reason string, at time.Time) bool {
	h := endpointHash(endpoint)
	if i := s.findDisabledIndexLocked(endpoint); i >= 0 {
		changed := false
		if s.disabled[i].Reason != reason {
			s.disabled[i].Reason = reason
			changed = true
		}
		if s.disabled[i].EndpointTail != endpointTail(endpoint) {
			s.disabled[i].EndpointTail = endpointTail(endpoint)
			s.disabled[i].EndpointHash = h
			changed = true
		}
		return changed
	}
	s.disabled = append(s.disabled, DisabledSubscription{
		EndpointHash: h,
		EndpointTail: endpointTail(endpoint),
		Reason:       reason,
		DisabledAt:   at,
	})
	if len(s.disabled) > maxDisabled {
		s.disabled = s.disabled[len(s.disabled)-maxDisabled:]
	}
	return true
}

func (s *Service) removeDisabledLocked(endpoint string) bool {
	i := s.findDisabledIndexLocked(endpoint)
	if i < 0 {
		return false
	}
	s.disabled = append(s.disabled[:i], s.disabled[i+1:]...)
	return true
}

// pruneDisabledLocked drops records older than the ~30 day retention.
func (s *Service) pruneDisabledLocked(now time.Time) bool {
	kept := s.disabled[:0]
	for _, d := range s.disabled {
		if now.Sub(d.DisabledAt) < disabledRetention {
			kept = append(kept, d)
		}
	}
	changed := len(kept) != len(s.disabled)
	s.disabled = kept
	return changed
}

// reconcileQuotaLocked aligns stored subscriptions with the configured quota
// at startup: a lowered quota that reaches used count starts a fresh 12h
// window now; raising the quota clears exhaustion while remaining usage is
// below the new limit.
func (s *Service) reconcileQuotaLocked(now time.Time, changed *bool) []string {
	var logs []string
	for i := range s.subs {
		sub := &s.subs[i]
		if sub.Used >= s.quota {
			if sub.ExhaustedAt.IsZero() {
				sub.ExhaustedAt = now
				*changed = true
				logs = append(logs, fmt.Sprintf("推播：此裝置的推播額度已用完（endpoint 末碼=%s，%d／%d 次），停止自動通知；12 小時內未補回將自動停用",
					endpointTail(sub.Endpoint), sub.Used, s.quota))
			}
		} else if !sub.ExhaustedAt.IsZero() {
			sub.ExhaustedAt = time.Time{}
			*changed = true
		}
	}
	return logs
}

// expireQuotaLocked removes subscriptions whose quota stayed exhausted for
// 12 hours and records them as auto-disabled (hash + tail only).
func (s *Service) expireQuotaLocked(now time.Time, subsChanged, disabledChanged *bool) []string {
	var expired []string
	kept := s.subs[:0]
	for _, sub := range s.subs {
		if !sub.ExhaustedAt.IsZero() && sub.Used >= s.quota && !now.Before(sub.ExhaustedAt.Add(quotaExpiry)) {
			delete(s.presence, sub.Endpoint)
			if s.addDisabledLocked(sub.Endpoint, "quota_expired", now) {
				*disabledChanged = true
			}
			*subsChanged = true
			expired = append(expired, endpointTail(sub.Endpoint))
			continue
		}
		kept = append(kept, sub)
	}
	s.subs = kept
	var logs []string
	for _, tail := range expired {
		logs = append(logs, fmt.Sprintf("推播：此裝置的推播額度用完後 12 小時內未補回，已自動停用並移除訂閱（endpoint 末碼=%s，剩 %d 台）", tail, len(s.subs)))
	}
	return logs
}

func (s *Service) expireSubscriptions(now time.Time) {
	var logs []string
	s.mu.Lock()
	var subsChanged, disabledChanged bool
	logs = append(logs, s.expireQuotaLocked(now, &subsChanged, &disabledChanged)...)
	if s.pruneDisabledLocked(now) {
		disabledChanged = true
	}
	if subsChanged {
		if err := s.saveSubsLocked(); err != nil {
			logs = append(logs, fmt.Sprintf("推播：寫回訂閱檔失敗：%v", err))
		}
	}
	if disabledChanged {
		if err := s.saveDisabledLocked(); err != nil {
			logs = append(logs, fmt.Sprintf("推播：寫回停用紀錄失敗：%v", err))
		}
	}
	s.mu.Unlock()
	for _, line := range logs {
		s.logf("%s", line)
	}
}

// RunMaintenance scans for 12-hour quota expirations once per minute until
// ctx is cancelled. The initial scan runs during startup (NewWithQuota).
func (s *Service) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.expireSubscriptions(now)
		}
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Status returns a snapshot for the panel.
func (s *Service) Status() Status {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{
		VAPIDPublicKey:  s.vapid.PublicKey,
		Subscriptions:   len(s.subs),
		PushQuota:       s.quota,
		Watching:        s.watch.Watching,
		LastEventType:   s.watch.LastEventType,
		LastNotifyTitle: s.watch.LastNotifyTitle,
		LastError:       s.watch.LastError,
	}
	if !s.watch.LastEventAt.IsZero() && now.Sub(s.watch.LastEventAt) < 24*time.Hour {
		st.LastEventAt = s.watch.LastEventAt.Format(time.RFC3339)
	}
	if !s.watch.LastNotifyAt.IsZero() && now.Sub(s.watch.LastNotifyAt) < 24*time.Hour {
		st.LastNotifyAt = s.watch.LastNotifyAt.Format(time.RFC3339)
	}
	st.ReceiptCount = s.watch.ReceiptCount
	if !s.watch.LastReceiptAt.IsZero() && now.Sub(s.watch.LastReceiptAt) < 24*time.Hour {
		st.LastReceiptAt = s.watch.LastReceiptAt.Format(time.RFC3339)
		st.LastReceiptOK = s.watch.LastReceiptOK
		st.LastReceiptTag = s.watch.LastReceiptTag
		st.LastReceiptError = s.watch.LastReceiptError
	}
	return st
}

type subscribeOutcome struct {
	count      int
	updated    bool
	hasOrigin  bool
	keyCreated bool
}

func (s *Service) addSubscription(sub webpush.Subscription, ua, origin string) (int, error) {
	out, err := s.addSubscriptionDetailed(sub, ua, origin)
	return out.count, err
}

func (s *Service) addSubscriptionDetailed(sub webpush.Subscription, ua, origin string) (subscribeOutcome, error) {
	var out subscribeOutcome
	if err := webpush.ValidateSubscription(sub); err != nil {
		return out, err
	}
	sub.Endpoint = strings.TrimSpace(sub.Endpoint)
	sub.Keys.P256DH = strings.TrimSpace(sub.Keys.P256DH)
	sub.Keys.Auth = strings.TrimSpace(sub.Keys.Auth)
	origin = normalizeOrigin(origin)
	now := time.Now()
	if len(ua) > 300 {
		ua = ua[:300]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for i := range s.subs {
		if s.subs[i].Endpoint == sub.Endpoint {
			s.subs[i].Subscription = sub
			s.subs[i].UpdatedAt = now
			s.subs[i].UserAgent = ua
			if origin != "" {
				s.subs[i].Origin = origin
			}
			if s.subs[i].ReceiptKey == "" {
				s.subs[i].ReceiptKey = newReceiptKey()
				out.keyCreated = true
			}
			// Explicit "訂閱推播" grants a fresh full quota and clears any
			// previous auto-disabled record for this endpoint.
			s.subs[i].Used = 0
			s.subs[i].ExhaustedAt = time.Time{}
			if s.removeDisabledLocked(sub.Endpoint) {
				if derr := s.saveDisabledLocked(); derr != nil {
					s.logf("推播：寫回停用紀錄失敗：%v", derr)
				}
			}
			out.updated = true
			out.hasOrigin = s.subs[i].Origin != ""
			found = true
			break
		}
	}
	if !found {
		if s.removeDisabledLocked(sub.Endpoint) {
			if derr := s.saveDisabledLocked(); derr != nil {
				s.logf("推播：寫回停用紀錄失敗：%v", derr)
			}
		}
		s.subs = append(s.subs, StoredSubscription{
			Subscription: sub,
			CreatedAt:    now,
			UpdatedAt:    now,
			UserAgent:    ua,
			Origin:       origin,
			ReceiptKey:   newReceiptKey(),
		})
		out.keyCreated = true
		out.hasOrigin = origin != ""
		if len(s.subs) > maxSubscriptions {
			drop := len(s.subs) - maxSubscriptions
			for _, old := range s.subs[:drop] {
				delete(s.presence, old.Endpoint)
			}
			s.subs = s.subs[drop:]
		}
	}
	out.count = len(s.subs)
	if err := s.saveSubsLocked(); err != nil {
		return out, err
	}
	return out, nil
}

func newReceiptKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// normalizeOrigin reduces a URL to its scheme://host origin, rejecting
// anything that is not plain http(s).
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// publicOrigin derives the origin the PWA is served from as seen by the
// browser: the Origin/Referer headers for same-origin API calls, otherwise the
// forwarded scheme and public Host that the tunnel preserves.
func publicOrigin(r *http.Request) string {
	if o := normalizeOrigin(r.Header.Get("Origin")); o != "" {
		return o
	}
	if o := normalizeOrigin(r.Header.Get("Referer")); o != "" {
		return o
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]))
	if scheme != "http" && scheme != "https" {
		h := strings.ToLower(host)
		switch {
		case r.TLS != nil:
			scheme = "https"
		case strings.HasPrefix(h, "127."), strings.HasPrefix(h, "localhost"), strings.HasPrefix(h, "[::1]"),
			strings.HasPrefix(h, "192.168."), strings.HasPrefix(h, "10."), strings.HasPrefix(h, "172."):
			scheme = "http"
		default:
			scheme = "https"
		}
	}
	return normalizeOrigin(scheme + "://" + host)
}

func (s *Service) removeSubscription(endpoint string) (int, error) {
	count, _, err := s.removeSubscriptionDetailed(endpoint)
	return count, err
}

func (s *Service) removeSubscriptionDetailed(endpoint string) (int, bool, error) {
	endpoint = strings.TrimSpace(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.subs)
	kept := s.subs[:0]
	for _, sub := range s.subs {
		if sub.Endpoint != endpoint {
			kept = append(kept, sub)
		}
	}
	s.subs = kept
	delete(s.presence, endpoint)
	removed := len(s.subs) != before
	if err := s.saveSubsLocked(); err != nil {
		return len(s.subs), removed, err
	}
	return len(s.subs), removed, nil
}

func (s *Service) removeEndpoints(endpoints []string) {
	if len(endpoints) == 0 {
		return
	}
	drop := make(map[string]bool, len(endpoints))
	for _, e := range endpoints {
		drop[e] = true
	}
	s.mu.Lock()
	for _, e := range endpoints {
		delete(s.presence, e)
	}
	kept := s.subs[:0]
	for _, sub := range s.subs {
		if !drop[sub.Endpoint] {
			kept = append(kept, sub)
		}
	}
	s.subs = kept
	if err := s.saveSubsLocked(); err != nil {
		s.logf("推播：寫回訂閱檔失敗：%v", err)
	}
	s.mu.Unlock()
}

// DeviceState is the host's view of one browser subscription endpoint. It is
// returned by /__voice/push/state, /heartbeat and /rotate.
type DeviceState struct {
	State          string `json:"state"` // active | disabled | none
	Quota          int    `json:"quota"`
	Used           int    `json:"used,omitempty"`
	Remaining      int    `json:"remaining"`
	Exhausted      bool   `json:"exhausted,omitempty"`
	ExhaustedAt    string `json:"exhaustedAt,omitempty"`
	DisabledReason string `json:"disabledReason,omitempty"`
	DisabledAt     string `json:"disabledAt,omitempty"`
	Replenished    bool   `json:"replenished,omitempty"`
}

func (s *Service) deviceStateLocked(endpoint string, now time.Time) DeviceState {
	endpoint = strings.TrimSpace(endpoint)
	if idx := s.findSubIndexLocked(endpoint); idx >= 0 {
		sub := s.subs[idx]
		remaining := s.quota - sub.Used
		if remaining < 0 {
			remaining = 0
		}
		st := DeviceState{
			State:     "active",
			Quota:     s.quota,
			Used:      sub.Used,
			Remaining: remaining,
			Exhausted: sub.Used >= s.quota || !sub.ExhaustedAt.IsZero(),
		}
		if !sub.ExhaustedAt.IsZero() {
			st.ExhaustedAt = sub.ExhaustedAt.Format(time.RFC3339)
		}
		return st
	}
	if idx := s.findDisabledIndexLocked(endpoint); idx >= 0 {
		d := s.disabled[idx]
		return DeviceState{
			State:          "disabled",
			Quota:          s.quota,
			Remaining:      0,
			DisabledReason: d.Reason,
			DisabledAt:     d.DisabledAt.Format(time.RFC3339),
		}
	}
	return DeviceState{State: "none", Quota: s.quota, Remaining: 0}
}

// replenishLocked refills the subscription at idx to the full quota and
// clears the 12-hour deadline. It reports whether anything changed (a full
// subscription produces no log line).
func (s *Service) replenishLocked(idx int, now time.Time) bool {
	sub := &s.subs[idx]
	if sub.Used == 0 && sub.ExhaustedAt.IsZero() {
		return false
	}
	sub.Used = 0
	sub.ExhaustedAt = time.Time{}
	return true
}

// rotateSubscription handles pushsubscriptionchange. Only a subscription that
// is still active on the host is moved to the new endpoint, carrying over the
// used count and exhaustion deadline. An auto-disabled old endpoint is not
// reactivated; the new endpoint is remembered as disabled so the page can
// still explain why and unsubscribe it. Unknown old endpoints are not
// registered.
func (s *Service) rotateSubscription(oldEndpoint string, sub webpush.Subscription, ua, origin string) (DeviceState, int, error) {
	if err := webpush.ValidateSubscription(sub); err != nil {
		return DeviceState{}, 0, err
	}
	oldEndpoint = strings.TrimSpace(oldEndpoint)
	sub.Endpoint = strings.TrimSpace(sub.Endpoint)
	sub.Keys.P256DH = strings.TrimSpace(sub.Keys.P256DH)
	sub.Keys.Auth = strings.TrimSpace(sub.Keys.Auth)
	origin = normalizeOrigin(origin)
	now := time.Now()
	if strings.TrimSpace(oldEndpoint) == "" {
		return DeviceState{State: "none", Quota: s.quota}, 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx := s.findSubIndexLocked(oldEndpoint); idx >= 0 {
		old := s.subs[idx]
		updated := StoredSubscription{
			Subscription: sub,
			CreatedAt:    old.CreatedAt,
			UpdatedAt:    now,
			UserAgent:    old.UserAgent,
			Origin:       old.Origin,
			ReceiptKey:   old.ReceiptKey,
			Used:         old.Used,
			ExhaustedAt:  old.ExhaustedAt,
		}
		if updated.CreatedAt.IsZero() {
			updated.CreatedAt = now
		}
		if ua != "" {
			updated.UserAgent = ua
		}
		if origin != "" {
			updated.Origin = origin
		}
		if updated.ReceiptKey == "" {
			updated.ReceiptKey = newReceiptKey()
		}
		// Drop a stale duplicate of the new endpoint if present elsewhere.
		if other := s.findSubIndexLocked(sub.Endpoint); other >= 0 && other != idx {
			delete(s.presence, s.subs[other].Endpoint)
			s.subs = append(s.subs[:other], s.subs[other+1:]...)
			if other < idx {
				idx--
			}
		}
		delete(s.presence, old.Endpoint)
		delete(s.presence, sub.Endpoint)
		s.subs[idx] = updated
		disabledChanged := s.removeDisabledLocked(sub.Endpoint)
		if disabledChanged {
			if derr := s.saveDisabledLocked(); derr != nil {
				s.logf("推播：寫回停用紀錄失敗：%v", derr)
			}
		}
		changedOld := old.Endpoint != sub.Endpoint
		if err := s.saveSubsLocked(); err != nil {
			return DeviceState{}, len(s.subs), err
		}
		if changedOld {
			remaining := s.quota - updated.Used
			if remaining < 0 {
				remaining = 0
			}
			s.logf("推播：此裝置的推播訂閱已輪替（舊 endpoint 末碼=%s → 新 endpoint 末碼=%s，額度沿用剩 %d／%d 次，共 %d 台）",
				endpointTail(old.Endpoint), endpointTail(sub.Endpoint), remaining, s.quota, len(s.subs))
		}
		return s.deviceStateLocked(sub.Endpoint, now), len(s.subs), nil
	}
	if oldIdx := s.findDisabledIndexLocked(oldEndpoint); oldIdx >= 0 {
		old := s.disabled[oldIdx]
		changed := s.addDisabledLocked(sub.Endpoint, old.Reason, old.DisabledAt)
		if changed {
			if err := s.saveDisabledLocked(); err != nil {
				return DeviceState{}, len(s.subs), err
			}
			s.logf("推播：已停用的推播訂閱嘗試輪替，不自動恢復（舊 endpoint 末碼=%s → 新 endpoint 末碼=%s）",
				endpointTail(oldEndpoint), endpointTail(sub.Endpoint))
		}
		return s.deviceStateLocked(sub.Endpoint, now), len(s.subs), nil
	}
	return DeviceState{State: "none", Quota: s.quota}, len(s.subs), nil
}

// Declarative Web Push (Safari 18.4+ / iOS 18.4+) lets the system display the
// notification directly from the encrypted payload, without running the
// service worker. Older Safari versions (16.4–18.3) and other browsers hand
// the same JSON to sw.js, which unwraps "notification" and shows it itself.
const declarativeWebPushVersion = 8030

type declarativeNotification struct {
	Title    string         `json:"title"`
	Body     string         `json:"body,omitempty"`
	Navigate string         `json:"navigate"`
	Tag      string         `json:"tag,omitempty"`
	Lang     string         `json:"lang,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

type declarativePush struct {
	WebPush      int                     `json:"web_push"`
	Notification declarativeNotification `json:"notification"`
}

// isApplePushEndpoint reports whether the subscription belongs to Apple's
// push service (Home Screen web apps on iPhone/iPad).
func isApplePushEndpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "push.apple.com" || strings.HasSuffix(h, ".push.apple.com")
}

// payloadFor builds the JSON plaintext for one subscription. Apple endpoints
// get Declarative Web Push when the public origin is known (so "navigate" is
// an absolute URL); everything else gets the classic Notification JSON that
// sw.js shows with showNotification().
func (s *Service) payloadFor(sub StoredSubscription, n Notification) ([]byte, error) {
	n.Rid = sub.ReceiptKey
	if isApplePushEndpoint(sub.Endpoint) && sub.Origin != "" && strings.TrimSpace(n.Title) != "" {
		data := map[string]any{
			"url":       n.URL,
			"kind":      n.Kind,
			"sessionId": n.SessionID,
			"timestamp": n.Timestamp,
		}
		if n.Rid != "" {
			data["rid"] = n.Rid
		}
		return json.Marshal(declarativePush{
			WebPush: declarativeWebPushVersion,
			Notification: declarativeNotification{
				Title:    n.Title,
				Body:     n.Body,
				Navigate: sub.Origin + "/",
				Tag:      n.Tag,
				Lang:     "zh-Hant",
				Data:     data,
			},
		})
	}
	return json.Marshal(n)
}

func isDeclarativePayload(payload []byte) bool {
	var probe struct {
		WebPush int `json:"web_push"`
	}
	return json.Unmarshal(payload, &probe) == nil && probe.WebPush == declarativeWebPushVersion
}

// foregroundLocked reports whether the device's page reported itself visible
// recently enough to skip an automatic notification. Expired entries are
// pruned lazily; false means the device is eligible to be notified.
func (s *Service) foregroundLocked(endpoint string, now time.Time) bool {
	at, ok := s.presence[endpoint]
	if !ok {
		return false
	}
	if now.Sub(at) > foregroundTTL {
		delete(s.presence, endpoint)
		return false
	}
	return true
}

// Notify encrypts and sends one automatic notification to every eligible
// stored subscription. Successful deliveries (HTTP 2xx) consume one quota
// unit; subscriptions whose page is visibly open, whose quota is exhausted or
// that already have a send in flight are skipped (not queued, no quota used).
func (s *Service) Notify(n Notification) (sent, failed, gone int) {
	return s.notify(n, true)
}

func (s *Service) notify(n Notification, consumeQuota bool) (sent, failed, gone int) {
	now := time.Now()
	s.mu.Lock()
	if len(s.subs) == 0 {
		s.mu.Unlock()
		return 0, 0, 0
	}
	jobs := make([]StoredSubscription, 0, len(s.subs))
	for _, sub := range s.subs {
		if consumeQuota {
			if s.foregroundLocked(sub.Endpoint, now) {
				continue
			}
			if sub.ExhaustedAt.After(time.Time{}) || sub.Used >= s.quota || s.inflight[sub.Endpoint] {
				continue
			}
			s.inflight[sub.Endpoint] = true
		}
		jobs = append(jobs, sub)
	}
	s.mu.Unlock()
	if len(jobs) == 0 {
		return 0, 0, 0
	}
	if n.Timestamp == 0 {
		n.Timestamp = now.UnixMilli()
	}
	if n.URL == "" {
		n.URL = "/"
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var goneEndpoints []string
	var lastErr error
	for _, sub := range jobs {
		wg.Add(1)
		go func(sub StoredSubscription) {
			defer wg.Done()
			if consumeQuota {
				defer func() {
					s.mu.Lock()
					delete(s.inflight, sub.Endpoint)
					s.mu.Unlock()
				}()
			}
			payload, perr := s.payloadFor(sub, n)
			if perr != nil {
				mu.Lock()
				failed++
				lastErr = perr
				mu.Unlock()
				return
			}
			declarative := isDeclarativePayload(payload)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			res, err := s.client.SendResult(ctx, s.vapid, sub.Subscription, payload)
			code := res.StatusCode
			if err == nil {
				var exhaustedLog string
				var saveErr error
				if consumeQuota {
					s.mu.Lock()
					if idx := s.findSubIndexLocked(sub.Endpoint); idx >= 0 {
						cur := &s.subs[idx]
						if cur.Used < s.quota {
							cur.Used++
							if cur.Used >= s.quota && cur.ExhaustedAt.IsZero() {
								cur.ExhaustedAt = time.Now()
								exhaustedLog = fmt.Sprintf("推播：此裝置的推播額度已用完（endpoint 末碼=%s，%d／%d 次），停止自動通知；12 小時內未補回將自動停用",
									endpointTail(cur.Endpoint), cur.Used, s.quota)
							}
							saveErr = s.saveSubsLocked()
						}
					}
					s.mu.Unlock()
					if saveErr != nil {
						s.logf("推播：寫回訂閱檔失敗：%v", saveErr)
					}
					if exhaustedLog != "" {
						s.logf("%s", exhaustedLog)
					}
				}
				mu.Lock()
				sent++
				mu.Unlock()
				if isApplePushEndpoint(sub.Endpoint) {
					format := "classic"
					if declarative {
						format = "declarative"
					}
					ids := ""
					if res.APNSID != "" {
						ids += "，" + "apns-id=" + res.APNSID
					}
					if res.APNSUniqueID != "" {
						ids += "，" + "apns-unique-id=" + res.APNSUniqueID
					}
					s.logf("推播：已送到 %s（HTTP %d，格式=%s%s）", shortEndpoint(sub.Endpoint), code, format, ids)
				}
				return
			}
			if errors.Is(err, webpush.ErrGone) {
				mu.Lock()
				gone++
				goneEndpoints = append(goneEndpoints, sub.Endpoint)
				mu.Unlock()
				return
			}
			mu.Lock()
			failed++
			lastErr = err
			mu.Unlock()
			s.logf("推播：傳送到 %s 失敗（HTTP %d）：%v", shortEndpoint(sub.Endpoint), code, err)
		}(sub)
	}
	wg.Wait()
	s.removeEndpoints(goneEndpoints)
	if failed > 0 && lastErr != nil {
		s.mu.Lock()
		s.watch.LastError = "推播傳送失敗：" + lastErr.Error()
		s.mu.Unlock()
	}
	return sent, failed, gone
}

// Test sends a test notification to all subscribed devices.
func (s *Service) Test() SendResult {
	s.mu.Lock()
	count := len(s.subs)
	s.mu.Unlock()
	if count == 0 {
		return SendResult{OK: false, Count: 0, Error: "尚未啟用任何裝置的推播，請先按「訂閱推播」。"}
	}
	sent, failed, gone := s.notify(testNotification(), false)
	res := SendResult{OK: sent > 0, Sent: sent, Failed: failed, Gone: gone, Count: count}
	if sent == 0 {
		res.Error = "測試通知沒有送達任何裝置（推播服務暫時拒絕或訂閱已失效），請再按一次「訂閱推播」。"
	} else if failed > 0 || gone > 0 {
		res.Error = ""
	}
	return res
}

// testNotification is the explicit test push. It carries no emoji so it can
// never be mistaken for a real completion/failure/question notification.
func testNotification() Notification {
	return Notification{
		Title: notifyTitle,
		Body:  notifyBodyTest,
		URL:   "/",
		Tag:   "yev-test",
		Kind:  "test",
	}
}

func (s *Service) setWatching(on bool, errText string) {
	s.mu.Lock()
	s.watch.Watching = on
	if errText != "" {
		s.watch.LastError = errText
	}
	s.mu.Unlock()
}

// WatchOpenCode follows OpenCode's event stream and pushes a notification
// whenever a top-level session finishes (success or failure) or needs the
// user's answer (a question form or permission request). It reconnects with
// backoff and blocks until ctx is cancelled.
func (s *Service) WatchOpenCode(ctx context.Context, baseURL, password string) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return
	}
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		client := opencode.NewClientRaw(baseURL, password)
		opened := false
		err := client.Events(ctx,
			notificationEventTypes,
			func() {
				opened = true
				backoff = 2 * time.Second
				s.setWatching(true, "")
				s.logf("推播：已連線 OpenCode 事件串流（等待完成、失敗與提問事件）")
			},
			func(ev opencode.Event) {
				s.handleEvent(ctx, client, ev)
			},
		)
		s.setWatching(false, "")
		if ctx.Err() != nil {
			return
		}
		if opened {
			backoff = 2 * time.Second
		}
		if err != nil {
			s.setWatching(false, err.Error())
		}
		s.logf("推播：OpenCode 事件串流中斷（%v），%s 後重連", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (s *Service) handleEvent(ctx context.Context, client *opencode.Client, ev opencode.Event) {
	now := time.Now()
	s.mu.Lock()
	s.watch.LastEventType = ev.Type
	s.watch.LastEventAt = now
	s.mu.Unlock()

	n, sessionID, dedupKey, dedupWindow, ok := notificationForEvent(ev)
	if !ok {
		return
	}

	// Completion/failure events for the same session within 4s are
	// duplicates; question/permission prompts are deduplicated by their own
	// event IDs so a reconnect cannot notify twice.
	s.mu.Lock()
	if last, exists := s.dedup[dedupKey]; exists && now.Sub(last) < dedupWindow {
		s.mu.Unlock()
		return
	}
	s.dedup[dedupKey] = now
	if len(s.dedup) > 256 {
		for k, t := range s.dedup {
			if now.Sub(t) > 10*time.Minute {
				delete(s.dedup, k)
			}
		}
	}
	count := len(s.subs)
	s.mu.Unlock()
	if count == 0 {
		return
	}

	// Subagent (child) sessions must not notify the phone separately.
	if sessionID != "" && s.isChildSession(ctx, client, sessionID) {
		return
	}

	sent, failed, gone := s.Notify(n)
	s.mu.Lock()
	if sent > 0 {
		s.watch.LastNotifyAt = time.Now()
		s.watch.LastNotifyTitle = n.Title
	}
	s.mu.Unlock()
	s.logf("推播：%s（session %s）→ 成功 %d、失敗 %d、失效 %d", ev.Type, sessionID, sent, failed, gone)
}

// notificationForEvent turns an OpenCode event into the push notification to
// send, the session to check for subagent ownership, and its dedup key/window.
func notificationForEvent(ev opencode.Event) (n Notification, sessionID, dedupKey string, dedupWindow time.Duration, ok bool) {
	switch ev.Type {
	case "session.execution.succeeded", "session.execution.failed":
		var data struct {
			SessionID string `json:"sessionID"`
		}
		_ = json.Unmarshal(ev.Data, &data)
		sid := strings.TrimSpace(data.SessionID)
		n = Notification{
			Title:     notifyTitle,
			Body:      notifyBodyCompleted,
			URL:       "/",
			Tag:       "yev-done-" + sanitizeTag(sid),
			Kind:      "completed",
			SessionID: sid,
		}
		if ev.Type == "session.execution.failed" {
			n.Body = notifyBodyFailed
			n.Tag = "yev-failed-" + sanitizeTag(sid)
			n.Kind = "failed"
		}
		return n, sid, ev.Type + "|" + sid, 4 * time.Second, true
	case "form.created":
		var data struct {
			Form struct {
				ID        string `json:"id"`
				SessionID string `json:"sessionID"`
			} `json:"form"`
		}
		_ = json.Unmarshal(ev.Data, &data)
		sid := strings.TrimSpace(data.Form.SessionID)
		id := strings.TrimSpace(data.Form.ID)
		if id == "" {
			id = strings.TrimSpace(ev.ID)
		}
		if id == "" {
			id = sid
		}
		key := "ask|form|" + id
		return questionNotification(sid, key), sid, key, 10 * time.Minute, true
	case "permission.asked":
		var data struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
		}
		_ = json.Unmarshal(ev.Data, &data)
		sid := strings.TrimSpace(data.SessionID)
		id := strings.TrimSpace(data.ID)
		if id == "" {
			id = strings.TrimSpace(ev.ID)
		}
		if id == "" {
			id = sid
		}
		key := "ask|permission|" + id
		return questionNotification(sid, key), sid, key, 10 * time.Minute, true
	default:
		return Notification{}, "", "", 0, false
	}
}

func questionNotification(sessionID, askKey string) Notification {
	// One notification per session: a newer question or permission request
	// replaces the previous one on the device instead of piling up.
	tag := sanitizeTag(sessionID)
	if tag == "session" {
		tag = sanitizeTag(askKey)
	}
	return Notification{
		Title:     notifyTitle,
		Body:      notifyBodyQuestion,
		URL:       "/",
		Tag:       "yev-question-" + tag,
		Kind:      "question",
		SessionID: sessionID,
	}
}

// isChildSession reports whether sessionID belongs to a subagent (child)
// session. Lookup failures fail open (notify) to avoid silently dropping work.
func (s *Service) isChildSession(ctx context.Context, client *opencode.Client, sessionID string) bool {
	s.mu.Lock()
	top, known := s.topSessions[sessionID]
	s.mu.Unlock()
	if known {
		return !top
	}
	if client == nil {
		return false
	}
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	sum, err := client.SessionSummary(tctx, sessionID)
	cancel()
	if err != nil {
		return false
	}
	top = strings.TrimSpace(sum.ParentID) == ""
	s.mu.Lock()
	s.topSessions[sessionID] = top
	if len(s.topSessions) > 200 {
		for k := range s.topSessions {
			if k != sessionID {
				delete(s.topSessions, k)
				break
			}
		}
	}
	s.mu.Unlock()
	return !top
}

func sanitizeTag(s string) string {
	if s == "" {
		return "session"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}

func shortEndpoint(ep string) string {
	ep = strings.TrimSpace(ep)
	if len(ep) <= 48 {
		return ep
	}
	return ep[:48] + "…"
}

// endpointTail returns only the final characters of a push endpoint for debug
// logs, so the long capability URL is never written to the daily log in full.
func endpointTail(ep string) string {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return "無"
	}
	const n = 8
	if len(ep) <= n {
		return ep
	}
	return "…" + ep[len(ep)-n:]
}

// uaTail keeps the informative end of a User-Agent (browser/OS version) for
// debug logs without writing the whole string.
func uaTail(ua string) string {
	ua = logOneLine(strings.TrimSpace(ua))
	if ua == "" {
		return "無"
	}
	const max = 48
	r := []rune(ua)
	if len(r) <= max {
		return ua
	}
	return "…" + string(r[len(r)-max:])
}

func logOneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func presentText(v string) string {
	if strings.TrimSpace(v) != "" {
		return "有"
	}
	return "無"
}

// receiptInput is the service worker's report that a push arrived and whether
// the notification could be shown.
type receiptInput struct {
	Rid        string `json:"rid"`
	Tag        string `json:"tag"`
	Kind       string `json:"kind"`
	OK         bool   `json:"ok"`
	Error      string `json:"error"`
	Permission string `json:"permission"`
	Standalone bool   `json:"standalone"`
}

func (s *Service) validReceiptKey(rid string) bool {
	rid = strings.TrimSpace(rid)
	if rid == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.subs {
		k := s.subs[i].ReceiptKey
		if k != "" && len(k) == len(rid) && subtle.ConstantTimeCompare([]byte(k), []byte(rid)) == 1 {
			return true
		}
	}
	return false
}

// handleReceipt records a delivery report posted by sw.js right after it
// shows (or fails to show) a notification. It is accepted either with the
// per-subscription ReceiptKey carried inside the encrypted push payload or
// with the normal OpenCode session cookie.
func (s *Service) handleReceipt(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var in receiptInput
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "推播回報格式錯誤"})
		return
	}
	now := time.Now()
	tag := truncateRunes(strings.TrimSpace(in.Tag), 80)
	authorized := s.validReceiptKey(in.Rid) || (s.authFn != nil && s.authFn(r))
	if !authorized {
		s.logf("推播：手機回報被拒絕（回報金鑰不符或未登入，tag=%s）", logOneLine(tag))
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "未授權的推播回報"})
		return
	}
	errText := truncateRunes(strings.TrimSpace(in.Error), 200)
	perm := truncateRunes(strings.TrimSpace(in.Permission), 24)
	s.mu.Lock()
	s.watch.LastReceiptAt = now
	s.watch.LastReceiptOK = in.OK
	s.watch.LastReceiptTag = tag
	s.watch.LastReceiptError = errText
	s.watch.ReceiptCount++
	s.mu.Unlock()
	if in.OK {
		s.logf("推播：手機回報已收到並顯示通知（tag=%s，權限=%s）", tag, perm)
	} else {
		s.logf("推播：手機回報收到推播但顯示通知失敗（tag=%s，錯誤=%s，權限=%s，standalone=%v）", tag, errText, perm, in.Standalone)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Handler serves the authenticated /__voice/push/* JSON endpoints.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/__voice/push/status", s.handleStatus)
	mux.HandleFunc("/__voice/push/subscribe", s.handleSubscribe)
	mux.HandleFunc("/__voice/push/unsubscribe", s.handleUnsubscribe)
	mux.HandleFunc("/__voice/push/unsubscribe-all", s.handleUnsubscribeAll)
	mux.HandleFunc("/__voice/push/state", s.handleState)
	mux.HandleFunc("/__voice/push/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("/__voice/push/rotate", s.handleRotate)
	mux.HandleFunc("/__voice/push/click", s.handleClick)
	mux.HandleFunc("/__voice/push/test", s.handleTest)
	mux.HandleFunc("/__voice/push/receipt", s.handleReceipt)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		// Receipts and notification-click reports authenticate themselves with
		// the per-subscription ReceiptKey inside the handler; everything else
		// requires the paired session cookie.
		p := r.URL.Path
		if p != "/__voice/push/receipt" && p != "/__voice/push/click" && s.authFn != nil && !s.authFn(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "需要先完成 OpenCode 配對（登入）才能設定推播。"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func methodAllowed(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "不支援的請求方法"})
	return false
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		Status
	}{OK: true, Status: s.Status()})
}

func (s *Service) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var sub webpush.Subscription
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&sub); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "推播訂閱資料格式錯誤"})
		return
	}
	out, err := s.addSubscriptionDetailed(sub, r.Header.Get("User-Agent"), publicOrigin(r))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "推播訂閱無效：" + err.Error()})
		return
	}
	action := "新增"
	if out.updated {
		action = "更新"
	}
	publicSite := "無"
	if out.hasOrigin {
		publicSite = "有"
	}
	receiptKey := "沿用"
	if out.keyCreated {
		receiptKey = "新配"
	}
	s.logf("推播：%s此裝置的推播訂閱（endpoint 末碼=%s，共 %d 台，公開網址=%s，回報金鑰=%s）",
		action, endpointTail(sub.Endpoint), out.count, publicSite, receiptKey)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"count":     out.count,
		"state":     "active",
		"quota":     s.quota,
		"used":      0,
		"remaining": s.quota,
	})
}

func (s *Service) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var in struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil || strings.TrimSpace(in.Endpoint) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少要取消的推播訂閱"})
		return
	}
	trimmed := strings.TrimSpace(in.Endpoint)
	count, removed, err := s.removeSubscriptionDetailed(trimmed)
	if err != nil {
		s.logf("推播：寫回訂閱檔失敗（endpoint 末碼=%s，剩 %d 台）：%v", endpointTail(trimmed), count, err)
	} else {
		what := "取消訂閱的裝置不在主機清單中"
		if removed {
			what = "已移除此裝置的推播訂閱"
		}
		s.logf("推播：%s（endpoint 末碼=%s，剩 %d 台，UA尾=%s，Origin=%s，Referer=%s）",
			what, endpointTail(trimmed), count, uaTail(r.Header.Get("User-Agent")),
			presentText(r.Header.Get("Origin")), presentText(r.Header.Get("Referer")))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": count})
}

// handleUnsubscribeAll removes every subscription stored on the host,
// including stale "zombie" endpoints whose devices are gone. The calling
// browser drops its own PushManager subscription separately; other devices
// show the unsubscribed guidance after their next refresh and can re-subscribe
// explicitly with the 「訂閱推播」 button.
func (s *Service) handleUnsubscribeAll(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	s.mu.Lock()
	removed := len(s.subs)
	s.subs = []StoredSubscription{}
	s.presence = map[string]time.Time{}
	err := s.saveSubsLocked()
	s.mu.Unlock()
	if err != nil {
		s.logf("推播：寫回訂閱檔失敗（取消全部訂閱，移除 %d 台）：%v", removed, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "無法寫回訂閱清單"})
		return
	}
	s.logf("推播：已停用所有裝置的推播訂閱（移除 %d 台，UA尾=%s，Origin=%s，Referer=%s）",
		removed, uaTail(r.Header.Get("User-Agent")), presentText(r.Header.Get("Origin")), presentText(r.Header.Get("Referer")))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": 0, "removed": removed})
}

type endpointInput struct {
	Endpoint string `json:"endpoint"`
}

func decodeEndpoint(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in endpointInput
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil || strings.TrimSpace(in.Endpoint) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少推播訂閱識別"})
		return "", false
	}
	return strings.TrimSpace(in.Endpoint), true
}

// handleState is the read-only per-device lookup used once on page load.
func (s *Service) handleState(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	ep, ok := decodeEndpoint(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	st := s.deviceStateLocked(ep, time.Now())
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		DeviceState
	}{OK: true, DeviceState: st})
}

type heartbeatInput struct {
	Endpoint string `json:"endpoint"`
	// Foreground is true only while the page is visible. Missing or false
	// clears any previous foreground report, so unknown clients never
	// suppress notifications.
	Foreground bool `json:"foreground"`
}

// handleHeartbeat is the page-online report. It refills only the reporting
// browser's own active subscription (never creates one), updates whether that
// device's page is currently visible, and is silent unless it actually
// refilled a used/exhausted quota.
func (s *Service) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var in heartbeatInput
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil || strings.TrimSpace(in.Endpoint) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少推播訂閱識別"})
		return
	}
	ep := strings.TrimSpace(in.Endpoint)
	now := time.Now()
	var st DeviceState
	var replenished bool
	var logLine string
	var saveErr error
	s.mu.Lock()
	idx := s.findSubIndexLocked(ep)
	if in.Foreground && idx >= 0 {
		s.presence[ep] = now
	} else {
		delete(s.presence, ep)
	}
	if idx >= 0 {
		usedBefore := s.subs[idx].Used
		exhaustedBefore := s.subs[idx].ExhaustedAt
		if s.replenishLocked(idx, now) {
			if err := s.saveSubsLocked(); err != nil {
				s.subs[idx].Used = usedBefore
				s.subs[idx].ExhaustedAt = exhaustedBefore
				saveErr = err
			} else {
				replenished = true
				logLine = fmt.Sprintf("推播：頁面在線，已補滿此裝置的推播額度（endpoint 末碼=%s，%d／%d 次，先前已用 %d 次）",
					endpointTail(ep), s.quota, s.quota, usedBefore)
			}
		}
	}
	st = s.deviceStateLocked(ep, now)
	s.mu.Unlock()
	if saveErr != nil {
		s.logf("推播：寫回訂閱檔失敗（endpoint 末碼=%s）：%v", endpointTail(ep), saveErr)
	}
	if logLine != "" {
		s.logf("%s", logLine)
	}
	st.Replenished = replenished
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		DeviceState
	}{OK: true, DeviceState: st})
}

// handleClick replenishes the subscription whose ReceiptKey is carried by a
// notification clicked in a classic (Service Worker) browser. Declarative
// iOS notifications instead open the page, where the heartbeat refills it.
func (s *Service) handleClick(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var in struct {
		Rid string `json:"rid"`
		Tag string `json:"tag"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "點擊回報格式錯誤"})
		return
	}
	rid := strings.TrimSpace(in.Rid)
	now := time.Now()
	s.mu.Lock()
	idx := -1
	if rid != "" {
		for i := range s.subs {
			k := s.subs[i].ReceiptKey
			if k != "" && len(k) == len(rid) && subtle.ConstantTimeCompare([]byte(k), []byte(rid)) == 1 {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "未授權的通知點擊回報"})
		return
	}
	ep := s.subs[idx].Endpoint
	usedBefore := s.subs[idx].Used
	exhaustedBefore := s.subs[idx].ExhaustedAt
	replenished := false
	var logLine string
	var saveErr error
	if s.replenishLocked(idx, now) {
		if err := s.saveSubsLocked(); err != nil {
			s.subs[idx].Used = usedBefore
			s.subs[idx].ExhaustedAt = exhaustedBefore
			saveErr = err
		} else {
			replenished = true
			logLine = fmt.Sprintf("推播：使用者點開推播通知，已補滿此裝置的推播額度（endpoint 末碼=%s，%d／%d 次，先前已用 %d 次）",
				endpointTail(ep), s.quota, s.quota, usedBefore)
		}
	}
	st := s.deviceStateLocked(ep, now)
	st.Replenished = replenished
	s.mu.Unlock()
	if saveErr != nil {
		s.logf("推播：寫回訂閱檔失敗（endpoint 末碼=%s）：%v", endpointTail(ep), saveErr)
	}
	if logLine != "" {
		s.logf("%s", logLine)
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		DeviceState
	}{OK: true, DeviceState: st})
}

// handleRotate handles pushsubscriptionchange: only an active subscription is
// moved to the new endpoint with its quota bookkeeping carried over.
func (s *Service) handleRotate(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	var in struct {
		OldEndpoint  string               `json:"oldEndpoint"`
		Subscription webpush.Subscription `json:"subscription"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, requestLimit)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "推播訂閱輪替資料格式錯誤"})
		return
	}
	st, count, err := s.rotateSubscription(in.OldEndpoint, in.Subscription, r.Header.Get("User-Agent"), publicOrigin(r))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "推播訂閱輪替無效：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
		DeviceState
	}{OK: true, Count: count, DeviceState: st})
}

func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	res := s.Test()
	s.logf("推播：測試通知 → 成功 %d、失敗 %d、失效 %d（共 %d 台）", res.Sent, res.Failed, res.Gone, res.Count)
	if res.OK {
		writeJSON(w, http.StatusOK, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
