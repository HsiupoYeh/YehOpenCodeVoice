package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yehopencodevoice/internal/webpush"
)

type fakePushService struct {
	mu     sync.Mutex
	hits   []pushHit
	status int
}

type pushHit struct {
	authHeader string
	encoding   string
	body       []byte
}

func (f *fakePushService) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.hits = append(f.hits, pushHit{
			authHeader: r.Header.Get("Authorization"),
			encoding:   r.Header.Get("Content-Encoding"),
			body:       body,
		})
		status := f.status
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusCreated
		}
		w.WriteHeader(status)
	})
}

func (f *fakePushService) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hits)
}

func (f *fakePushService) last() pushHit {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hits) == 0 {
		return pushHit{}
	}
	return f.hits[len(f.hits)-1]
}

func newSubForTest(t *testing.T, endpoint string) webpush.Subscription {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return webpush.Subscription{
		Endpoint: endpoint,
		Keys: webpush.Keys{
			P256DH: base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(auth),
		},
	}
}

func doJSON(t *testing.T, method, url, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestServiceEndpointsAndTestPush(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	dir := t.TempDir()
	svc, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(svc.VAPIDPublicKey()) != 87 {
		t.Fatalf("bad VAPID public key: %q", svc.VAPIDPublicKey())
	}
	svc.SetAuth(func(r *http.Request) bool { return r.Header.Get("X-Test-Auth") == "ok" })
	gw := httptest.NewServer(svc.Handler())
	defer gw.Close()

	// unauthorized requests are rejected
	code, out := doJSON(t, http.MethodGet, gw.URL+"/__voice/push/status", "", nil)
	if code != http.StatusUnauthorized || out["ok"] != false {
		t.Fatalf("unauthorized status: %d %v", code, out)
	}
	auth := map[string]string{"X-Test-Auth": "ok"}

	code, out = doJSON(t, http.MethodGet, gw.URL+"/__voice/push/status", "", auth)
	if code != http.StatusOK || out["ok"] != true || out["vapidPublicKey"] != svc.VAPIDPublicKey() {
		t.Fatalf("status: %d %v", code, out)
	}
	if out["subscriptions"].(float64) != 0 || out["watching"] != false {
		t.Fatalf("unexpected initial status: %v", out)
	}

	// test with no subscribers reports a clear error
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/test", "", auth)
	if code != http.StatusOK || out["ok"] != false || out["error"] == "" {
		t.Fatalf("empty test: %d %v", code, out)
	}

	// invalid subscription is rejected
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/subscribe", `{"endpoint":"http://evil.example.com/x","keys":{"p256dh":"AA","auth":"AA"}}`, auth)
	if code != http.StatusBadRequest || out["ok"] != false {
		t.Fatalf("invalid subscribe: %d %v", code, out)
	}
	// wrong method
	code, _ = doJSON(t, http.MethodGet, gw.URL+"/__voice/push/subscribe", "", auth)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("GET subscribe = %d", code)
	}

	// valid subscription (sent with a public Origin header like the PWA does)
	sub := newSubForTest(t, srv.URL+"/push/one")
	subJSON, _ := json.Marshal(sub)
	subHeaders := map[string]string{"X-Test-Auth": "ok", "Origin": "https://site.example.opentunnel.xyz", "User-Agent": "iPhone Safari"}
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/subscribe", string(subJSON), subHeaders)
	if code != http.StatusOK || out["ok"] != true || out["count"].(float64) != 1 {
		t.Fatalf("subscribe: %d %v", code, out)
	}
	svc.mu.Lock()
	stored := svc.subs[0]
	svc.mu.Unlock()
	if stored.Origin != "https://site.example.opentunnel.xyz" {
		t.Fatalf("public origin not stored: %q", stored.Origin)
	}
	if len(stored.ReceiptKey) != 32 {
		t.Fatalf("receipt key not generated: %q", stored.ReceiptKey)
	}
	// submitting the same endpoint again updates rather than duplicates and keeps the receipt key
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/subscribe", string(subJSON), subHeaders)
	if code != http.StatusOK || out["count"].(float64) != 1 {
		t.Fatalf("resubscribe: %d %v", code, out)
	}
	svc.mu.Lock()
	if svc.subs[0].ReceiptKey != stored.ReceiptKey || svc.subs[0].Origin != stored.Origin {
		t.Fatalf("resubscribe changed identity fields: %+v", svc.subs[0])
	}
	svc.mu.Unlock()

	// test push reaches the push service with VAPID + aes128gcm
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/test", "", auth)
	if code != http.StatusOK || out["ok"] != true || out["sent"].(float64) != 1 || out["count"].(float64) != 1 {
		t.Fatalf("test push: %d %v", code, out)
	}
	hit := pushSrv.last()
	if hit.encoding != "aes128gcm" || !strings.HasPrefix(hit.authHeader, "vapid t=") || !strings.Contains(hit.authHeader, ", k="+svc.VAPIDPublicKey()) {
		t.Fatalf("push headers: %+v", hit)
	}
	if len(hit.body) < 100 || hit.body[0] == '{' {
		t.Fatalf("push body does not look encrypted (len %d)", len(hit.body))
	}

	// Delivery receipts: an unknown ReceiptKey without a cookie is rejected.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/receipt", `{"rid":"nope","tag":"yev-test","ok":true}`, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("receipt with bad rid should be 401, got %d %v", code, out)
	}
	// A valid ReceiptKey (sent inside the encrypted payload) is accepted without the cookie.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/receipt", `{"rid":"`+stored.ReceiptKey+`","tag":"yev-test","kind":"test","ok":true,"permission":"granted"}`, nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("receipt with valid rid: %d %v", code, out)
	}
	stR := svc.Status()
	if stR.ReceiptCount != 1 || !stR.LastReceiptOK || stR.LastReceiptTag != "yev-test" || stR.LastReceiptAt == "" || stR.LastReceiptError != "" {
		t.Fatalf("receipt status not recorded: %+v", stR)
	}
	// A failed display is recorded with its error, and cookie auth still works without a rid.
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/receipt", `{"tag":"yev-done-x","kind":"completed","ok":false,"error":"TypeError: showNotification failed","permission":"granted"}`, auth)
	if code != http.StatusOK {
		t.Fatalf("receipt with cookie: %d", code)
	}
	stR = svc.Status()
	if stR.ReceiptCount != 2 || stR.LastReceiptOK || !strings.Contains(stR.LastReceiptError, "showNotification failed") || stR.LastReceiptTag != "yev-done-x" {
		t.Fatalf("failed receipt not recorded: %+v", stR)
	}
	// Receipts must not be readable or writable anonymously through GET / status.
	code, _ = doJSON(t, http.MethodGet, gw.URL+"/__voice/push/receipt", "", auth)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("GET receipt = %d", code)
	}

	// persistence: a new Service instance loads the same key and subscription
	svc2, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if svc2.VAPIDPublicKey() != svc.VAPIDPublicKey() {
		t.Fatal("VAPID key changed across restart")
	}
	if svc2.Status().Subscriptions != 1 {
		t.Fatalf("subscriptions not persisted: %d", svc2.Status().Subscriptions)
	}

	// unsubscribe
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe", `{"endpoint":"`+sub.Endpoint+`"}`, auth)
	if code != http.StatusOK || out["count"].(float64) != 0 {
		t.Fatalf("unsubscribe: %d %v", code, out)
	}

	// gone (410) subscriptions are pruned automatically
	sub2 := newSubForTest(t, srv.URL+"/push/two")
	if _, err := svc.addSubscription(sub2, "test", ""); err != nil {
		t.Fatal(err)
	}
	pushSrv.mu.Lock()
	pushSrv.status = http.StatusGone
	pushSrv.mu.Unlock()
	sent, failed, gone := svc.Notify(Notification{Title: "x", Body: "y"})
	if sent != 0 || failed != 0 || gone != 1 {
		t.Fatalf("notify gone: sent=%d failed=%d gone=%d", sent, failed, gone)
	}
	if svc.Status().Subscriptions != 0 {
		t.Fatalf("gone subscription was not removed: %d", svc.Status().Subscriptions)
	}
}

func TestWatchOpenCodeEvents(t *testing.T) {
	pushSrv := &fakePushService{}
	pushSrv.status = http.StatusCreated
	pushHTTP := httptest.NewServer(pushSrv.handler())
	defer pushHTTP.Close()

	var eventAuthOK, typesSeen bool
	eventStart := make(chan struct{})
	oc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/event":
			user, pass, ok := r.BasicAuth()
			if !ok || user != "opencode" || pass != "secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			types := r.URL.Query()["types"]
			wantTypes := []string{"session.execution.succeeded", "session.execution.failed", "form.created", "permission.asked"}
			if len(types) == len(wantTypes) && types[0] == wantTypes[0] && types[1] == wantTypes[1] && types[2] == wantTypes[2] && types[3] == wantTypes[3] {
				typesSeen = true
			}
			eventAuthOK = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			send := func(payload string) {
				_, _ = io.WriteString(w, "data: "+payload+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			send(`{"id":"evt_1","type":"server.connected","data":{}}`)
			close(eventStart)
			send(`{"id":"evt_2","type":"session.execution.succeeded","data":{"sessionID":"ses_child"}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_3","type":"session.execution.succeeded","data":{"sessionID":"ses_main"}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_4","type":"session.execution.succeeded","data":{"sessionID":"ses_main"}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_5","type":"session.execution.failed","data":{"sessionID":"ses_main"}}`)
			time.Sleep(120 * time.Millisecond)
			// Question form and permission request both notify once; the same
			// prompt id repeated or belonging to a child session is ignored.
			send(`{"id":"evt_6","type":"form.created","data":{"form":{"id":"frm_1","sessionID":"ses_main","title":"選哪個？","fields":[]}}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_7","type":"form.created","data":{"form":{"id":"frm_1","sessionID":"ses_main","title":"選哪個？","fields":[]}}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_8","type":"permission.asked","data":{"id":"per_1","sessionID":"ses_main","action":"bash","resources":[]}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_9","type":"permission.asked","data":{"id":"per_child","sessionID":"ses_child","action":"bash","resources":[]}}`)
			time.Sleep(120 * time.Millisecond)
			send(`{"id":"evt_10","type":"permission.asked","data":{"id":"per_1","sessionID":"ses_main","action":"bash","resources":[]}}`)
			// keep the stream open like the real OpenCode server
			<-r.Context().Done()
		case strings.HasPrefix(r.URL.Path, "/api/session/"):
			if user, pass, ok := r.BasicAuth(); !ok || user != "opencode" || pass != "secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/api/session/")
			switch id {
			case "ses_main":
				_, _ = io.WriteString(w, `{"data":{"id":"ses_main","title":"修正登入流程"}}`)
			case "ses_child":
				_, _ = io.WriteString(w, `{"data":{"id":"ses_child","title":"subagent","parentID":"ses_main"}}`)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer oc.Close()

	svc, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := newSubForTest(t, pushHTTP.URL+"/push/watcher")
	if _, err := svc.addSubscription(sub, "test", ""); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { svc.WatchOpenCode(ctx, oc.URL, "secret"); done <- nil }()

	deadline := time.Now().Add(5 * time.Second)
	for pushSrv.count() < 4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if pushSrv.count() != 4 {
		t.Fatalf("expected 4 pushes (main succeeded + failed + form + permission; child and duplicates ignored), got %d", pushSrv.count())
	}
	// give any stray duplicate time to arrive
	time.Sleep(300 * time.Millisecond)
	if pushSrv.count() != 4 {
		t.Fatalf("duplicate notification was sent: count=%d", pushSrv.count())
	}
	if !eventAuthOK || !typesSeen {
		t.Fatalf("event stream request not as expected: authOK=%v typesSeen=%v", eventAuthOK, typesSeen)
	}
	if st := svc.Status(); st.Watching != true || st.LastEventType != "permission.asked" || st.LastNotifyTitle != "OpenCode" {
		t.Fatalf("unexpected status: %+v", st)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("WatchOpenCode did not stop on cancel")
	}
}

func TestPayloadForAppleDeclarativeAndClassicFallback(t *testing.T) {
	svc, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	apple := newSubForTest(t, "https://web.push.apple.com/Qtest")
	if _, err := svc.addSubscription(apple, "iPhone Safari", "https://site.example.opentunnel.xyz/"); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	stored := svc.subs[0]
	svc.mu.Unlock()
	if stored.Origin != "https://site.example.opentunnel.xyz" {
		t.Fatalf("origin not normalized: %q", stored.Origin)
	}
	if len(stored.ReceiptKey) != 32 {
		t.Fatalf("receipt key not generated: %q", stored.ReceiptKey)
	}
	n := Notification{
		Title:     "OpenCode",
		Body:      "✅ 任務完成",
		URL:       "/",
		Tag:       "yev-done-ses_abc",
		Kind:      "completed",
		SessionID: "ses_abc",
		Timestamp: 1766700000000,
	}
	payload, err := svc.payloadFor(stored, n)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		WebPush      int `json:"web_push"`
		Notification struct {
			Title    string `json:"title"`
			Body     string `json:"body"`
			Navigate string `json:"navigate"`
			Tag      string `json:"tag"`
			Lang     string `json:"lang"`
			Data     struct {
				URL       string `json:"url"`
				Kind      string `json:"kind"`
				SessionID string `json:"sessionId"`
				Rid       string `json:"rid"`
				Timestamp int64  `json:"timestamp"`
			} `json:"data"`
		} `json:"notification"`
	}
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("declarative payload is not valid JSON: %v (%s)", err, payload)
	}
	if got.WebPush != 8030 {
		t.Fatalf("web_push = %d, want 8030", got.WebPush)
	}
	nt := got.Notification
	if nt.Title != n.Title || nt.Body != n.Body || nt.Tag != n.Tag || nt.Lang != "zh-Hant" {
		t.Fatalf("declarative notification fields: %+v", nt)
	}
	if nt.Navigate != "https://site.example.opentunnel.xyz/" {
		t.Fatalf("navigate must be an absolute URL on the public origin: %q", nt.Navigate)
	}
	if nt.Data.URL != "/" || nt.Data.Kind != "completed" || nt.Data.SessionID != "ses_abc" || nt.Data.Rid != stored.ReceiptKey || nt.Data.Timestamp != n.Timestamp {
		t.Fatalf("declarative data: %+v", nt.Data)
	}
	// Top-level classic fields must not be present alongside web_push.
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw["title"]; has || raw["web_push"].(float64) != 8030 {
		t.Fatalf("unexpected declarative JSON: %s", payload)
	}
	if _, has := raw["rid"]; has {
		t.Fatalf("receipt key must only be nested in data.rid: %s", payload)
	}

	// Without a known origin (e.g. subscribed under an older version before it
	// was re-registered) Apple endpoints fall back to the classic payload.
	noOrigin := stored
	noOrigin.Origin = ""
	classic, err := svc.payloadFor(noOrigin, n)
	if err != nil {
		t.Fatal(err)
	}
	var cn Notification
	if err := json.Unmarshal(classic, &cn); err != nil || cn.Title != n.Title || cn.Rid != stored.ReceiptKey || cn.Tag != n.Tag {
		t.Fatalf("classic fallback payload: %v %+v", err, cn)
	}

	// Non-Apple endpoints always get the classic payload with the receipt key.
	svc2, _ := New(t.TempDir(), nil)
	chrome := newSubForTest(t, "https://fcm.googleapis.com/fcm/send/abc")
	svc2.mu.Lock()
	svc2.subs = append(svc2.subs, StoredSubscription{Subscription: chrome, Origin: "https://site.example.opentunnel.xyz", ReceiptKey: "rk"})
	csub := svc2.subs[0]
	svc2.mu.Unlock()
	out, err := svc2.payloadFor(csub, n)
	if err != nil {
		t.Fatal(err)
	}
	var cc map[string]any
	if err := json.Unmarshal(out, &cc); err != nil {
		t.Fatal(err)
	}
	if _, isDecl := cc["web_push"]; isDecl || cc["rid"] != "rk" || cc["title"] != n.Title {
		t.Fatalf("classic payload for non-Apple endpoint: %v", cc)
	}
}

func TestPublicOriginAndEndpointDetection(t *testing.T) {
	r1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8099/__voice/push/subscribe", nil)
	r1.Header.Set("Origin", "https://site.abc.opentunnel.xyz")
	if got := publicOrigin(r1); got != "https://site.abc.opentunnel.xyz" {
		t.Fatalf("origin header: publicOrigin = %q", got)
	}
	r2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8099/__voice/push/subscribe", nil)
	r2.Host = "site.abc.opentunnel.xyz"
	r2.Header.Set("X-Forwarded-Proto", "https")
	if got := publicOrigin(r2); got != "https://site.abc.opentunnel.xyz" {
		t.Fatalf("forwarded: publicOrigin = %q", got)
	}
	// Referer is used when Origin is absent; local httptest hosts stay http.
	r3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8099/__voice/push/subscribe", nil)
	if got := publicOrigin(r3); got != "http://127.0.0.1:8099" {
		t.Fatalf("loopback origin = %q", got)
	}
	r4 := httptest.NewRequest(http.MethodPost, "http://site.abc.opentunnel.xyz/__voice/push/subscribe", nil)
	r4.Header.Set("Referer", "http://site.abc.opentunnel.xyz/some/page")
	if got := publicOrigin(r4); got != "http://site.abc.opentunnel.xyz" {
		t.Fatalf("referer origin = %q", got)
	}
	if normalizeOrigin("null") != "" || normalizeOrigin("javascript:alert(1)") != "" || normalizeOrigin("https://evil.test/path") != "https://evil.test" {
		t.Fatal("origin normalization is wrong")
	}
	if !isApplePushEndpoint("https://web.push.apple.com/Q123") || isApplePushEndpoint("https://fcm.googleapis.com/fcm/send/x") || isApplePushEndpoint("https://evilpush.apple.com.attacker.test/x") {
		t.Fatal("apple endpoint detection is wrong")
	}
}

func TestPushUnsubscribeAll(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	svc, err := New(dir, logf)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAuth(func(r *http.Request) bool { return r.Header.Get("X-Test-Auth") == "ok" })
	gw := httptest.NewServer(svc.Handler())
	defer gw.Close()
	lastLog := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(logs) == 0 {
			return ""
		}
		return logs[len(logs)-1]
	}
	subA := newSubForTest(t, "https://web.push.apple.com/QZombieTail0001")
	subB := newSubForTest(t, "https://web.push.apple.com/QZombieTail0002")
	if _, err := svc.addSubscriptionDetailed(subA, "UA", "https://site.example.opentunnel.xyz"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.addSubscriptionDetailed(subB, "UA", "https://site.example.opentunnel.xyz"); err != nil {
		t.Fatal(err)
	}

	// Only POST is allowed and authentication is still required.
	if code, _ := doJSON(t, http.MethodGet, gw.URL+"/__voice/push/unsubscribe-all", "", map[string]string{"X-Test-Auth": "ok"}); code != http.StatusMethodNotAllowed {
		t.Fatalf("unsubscribe-all GET code = %d", code)
	}
	if code, _ := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe-all", `{}`, nil); code != http.StatusUnauthorized {
		t.Fatalf("unsubscribe-all without auth code = %d", code)
	}

	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe-all", `{}`, map[string]string{
		"X-Test-Auth": "ok",
		"User-Agent":  "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) Mobile/15E148 Safari/604.1",
	})
	if code != http.StatusOK || out["ok"] != true || out["count"].(float64) != 0 || out["removed"].(float64) != 2 {
		t.Fatalf("unsubscribe-all: %d %v", code, out)
	}
	if got := lastLog(); !strings.Contains(got, "已停用所有裝置的推播訂閱") || !strings.Contains(got, "移除 2 台") {
		t.Fatalf("unsubscribe-all log: %q", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "QZombieTail") || strings.TrimSpace(string(data)) != "[]" {
		t.Fatalf("subscriptions file after unsubscribe-all: %q", string(data))
	}
	// A second call removes nothing and still succeeds.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe-all", `{}`, map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["removed"].(float64) != 0 {
		t.Fatalf("unsubscribe-all second call: %d %v", code, out)
	}
	code, out = doJSON(t, http.MethodGet, gw.URL+"/__voice/push/status", "", map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["subscriptions"].(float64) != 0 {
		t.Fatalf("status after unsubscribe-all: %d %v", code, out)
	}
}

func TestPushDebugLogs(t *testing.T) {
	const iphoneUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.7.5 Mobile/15E148 Safari/604.1"
	dir := t.TempDir()
	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	svc, err := New(dir, logf)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAuth(func(r *http.Request) bool { return r.Header.Get("X-Test-Auth") == "ok" })
	gw := httptest.NewServer(svc.Handler())
	defer gw.Close()
	lastLog := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(logs) == 0 {
			return ""
		}
		return logs[len(logs)-1]
	}
	// new subscription: added, origin stored, receipt key generated
	sub := newSubForTest(t, "https://web.push.apple.com/QSubscribeTail1234")
	subJSON, _ := json.Marshal(sub)
	hdrs := map[string]string{
		"X-Test-Auth": "ok",
		"Origin":      "https://site.example.opentunnel.xyz",
		"User-Agent":  iphoneUA,
	}
	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/subscribe", string(subJSON), hdrs)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("subscribe: %d %v", code, out)
	}
	if got := lastLog(); !strings.Contains(got, "新增此裝置的推播訂閱") || !strings.Contains(got, "Tail1234") || !strings.Contains(got, "共 1 台") || !strings.Contains(got, "公開網址=有") || !strings.Contains(got, "回報金鑰=新配") {
		t.Fatalf("new subscribe log: %q", got)
	}
	if strings.Contains(lastLog(), "QSubscribeTail1234") {
		t.Fatalf("subscribe log leaked full endpoint: %q", lastLog())
	}

	// same endpoint again: updated and receipt key reused
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/subscribe", string(subJSON), hdrs)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("resubscribe: %d %v", code, out)
	}
	if got := lastLog(); !strings.Contains(got, "更新此裝置的推播訂閱") || !strings.Contains(got, "共 1 台") || !strings.Contains(got, "回報金鑰=沿用") {
		t.Fatalf("update subscribe log: %q", got)
	}

	// no public origin recorded (e.g. a request without Origin/Referer/Host)
	sub2 := newSubForTest(t, "https://web.push.apple.com/QSecondTail5678")
	o2, err := svc.addSubscriptionDetailed(sub2, "UA", "")
	if err != nil {
		t.Fatal(err)
	}
	if o2.count != 2 || o2.updated || o2.hasOrigin || !o2.keyCreated {
		t.Fatalf("addSubscriptionDetailed no-origin outcome: %+v", o2)
	}

	// unsubscribe a missing endpoint is logged
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe", `{"endpoint":"https://web.push.apple.com/QMissingTail9012"}`, map[string]string{
		"X-Test-Auth": "ok",
		"User-Agent":  iphoneUA,
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("unsubscribe missing: %d %v", code, out)
	}
	if got := lastLog(); !strings.Contains(got, "不在主機清單中") || !strings.Contains(got, "Tail9012") || !strings.Contains(got, "剩 2 台") || !strings.Contains(got, "Origin=無") || !strings.Contains(got, "Referer=無") {
		t.Fatalf("unsubscribe missing log: %q", got)
	}

	// unsubscribe an existing endpoint records remaining count, UA tail and headers
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/unsubscribe", `{"endpoint":"`+sub.Endpoint+`"}`, map[string]string{
		"X-Test-Auth": "ok",
		"User-Agent":  iphoneUA,
		"Origin":      "https://site.example.opentunnel.xyz",
	})
	if code != http.StatusOK || out["count"].(float64) != 1 {
		t.Fatalf("unsubscribe existing: %d %v", code, out)
	}
	if got := lastLog(); !strings.Contains(got, "已移除此裝置的推播訂閱") || !strings.Contains(got, "Tail1234") || !strings.Contains(got, "剩 1 台") || !strings.Contains(got, "UA尾=…") || !strings.Contains(got, "Mobile/15E148 Safari/604.1") || !strings.Contains(got, "Origin=有") || !strings.Contains(got, "Referer=無") {
		t.Fatalf("unsubscribe existing log: %q", got)
	}

	// rejected receipt logs the tag but not the attempted key
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/receipt", `{"rid":"badkey","tag":"yev-done\nline2","ok":true}`, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("bad receipt code = %d", code)
	}
	if got := lastLog(); !strings.Contains(got, "手機回報被拒絕") || !strings.Contains(got, "tag=yev-done line2") || strings.Contains(got, "badkey") {
		t.Fatalf("rejected receipt log: %q", got)
	}
}
