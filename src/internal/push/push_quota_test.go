package push

import (
	"encoding/json"
	"fmt"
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

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (l *logSink) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logSink) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.lines)
}

func (l *logSink) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == 0 {
		return ""
	}
	return l.lines[len(l.lines)-1]
}

func (l *logSink) contains(sub string) bool {
	for _, line := range l.all() {
		if strings.Contains(line, sub) {
			return true
		}
	}
	return false
}

func quotaTestGateway(t *testing.T, svc *Service) *httptest.Server {
	t.Helper()
	svc.SetAuth(func(r *http.Request) bool { return r.Header.Get("X-Test-Auth") == "ok" })
	gw := httptest.NewServer(svc.Handler())
	t.Cleanup(gw.Close)
	return gw
}

func quotaTestSubscribe(t *testing.T, gwURL string, sub webpush.Subscription) map[string]any {
	t.Helper()
	body, _ := json.Marshal(sub)
	code, out := doJSON(t, http.MethodPost, gwURL+"/__voice/push/subscribe", string(body), map[string]string{
		"X-Test-Auth": "ok",
		"Origin":      "https://site.example.opentunnel.xyz",
		"User-Agent":  "iPhone Safari",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("subscribe: %d %v", code, out)
	}
	return out
}

func TestPushQuotaConsumeSkipReplenishAndTestPush(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	logs := &logSink{}
	dir := t.TempDir()
	svc, err := NewWithQuota(dir, 3, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	if svc.client.TTL != 43200 {
		t.Fatalf("push TTL = %d, want 43200 (12h)", svc.client.TTL)
	}
	gw := quotaTestGateway(t, svc)

	subA := newSubForTest(t, srv.URL+"/push/QQuotaTail0001")
	subB := newSubForTest(t, srv.URL+"/push/QuotaTail0002")
	out := quotaTestSubscribe(t, gw.URL, subA)
	if out["quota"].(float64) != 3 || out["remaining"].(float64) != 3 || out["state"] != "active" {
		t.Fatalf("subscribe quota fields: %v", out)
	}
	quotaTestSubscribe(t, gw.URL, subB)

	// The test notification neither consumes quota nor fills it up.
	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/test", "", map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["sent"].(float64) != 2 {
		t.Fatalf("test push: %d %v", code, out)
	}
	if hits := pushSrv.count(); hits != 2 {
		t.Fatalf("test push hits = %d, want 2", hits)
	}
	svc.mu.Lock()
	for _, s := range svc.subs {
		if s.Used != 0 || !s.ExhaustedAt.IsZero() {
			t.Fatalf("test push changed quota: %+v", s)
		}
	}
	svc.mu.Unlock()

	// Three automatic notifications are delivered; each consumes one unit.
	for i := 1; i <= 3; i++ {
		sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"})
		if sent != 2 || failed != 0 || gone != 0 {
			t.Fatalf("notify #%d: sent=%d failed=%d gone=%d", i, sent, failed, gone)
		}
	}
	if hits := pushSrv.count(); hits != 8 {
		t.Fatalf("hits = %d, want 8", hits)
	}
	svc.mu.Lock()
	for _, s := range svc.subs {
		if s.Used != 3 || s.ExhaustedAt.IsZero() {
			t.Fatalf("quota not exhausted after 3 pushes: used=%d exhaustedAt=%v", s.Used, s.ExhaustedAt)
		}
		if got := s.ExhaustedAt; time.Since(got) > time.Minute {
			t.Fatalf("exhaustedAt not recent: %v", got)
		}
	}
	firstExhausted := map[string]time.Time{}
	for _, s := range svc.subs {
		firstExhausted[s.Endpoint] = s.ExhaustedAt
	}
	svc.mu.Unlock()
	if got := logs.last(); !strings.Contains(got, "推播額度已用完") || !strings.Contains(got, "3／3 次") || !strings.Contains(got, "12 小時內未補回將自動停用") {
		t.Fatalf("exhaustion log: %q", got)
	}
	if strings.Contains(strings.Join(logs.all(), "\n"), "QQuotaTail0001") || strings.Contains(strings.Join(logs.all(), "\n"), "QuotaTail0002") {
		t.Fatalf("logs leaked full endpoint: %v", logs.all())
	}

	// Once exhausted, automatic notifications are skipped silently (no delivery, no queue).
	beforeLogs := logs.count()
	sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"})
	if sent != 0 || failed != 0 || gone != 0 {
		t.Fatalf("exhausted notify: sent=%d failed=%d gone=%d", sent, failed, gone)
	}
	if hits := pushSrv.count(); hits != 8 {
		t.Fatalf("exhausted subscription was still sent: hits=%d", hits)
	}
	if logs.count() != beforeLogs {
		t.Fatalf("skipping exhausted subs logged: %v", logs.all()[beforeLogs:])
	}

	// 測試通知 still works while exhausted, consumes nothing and does not refill.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/test", "", map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["sent"].(float64) != 2 {
		t.Fatalf("test push while exhausted: %d %v", code, out)
	}
	svc.mu.Lock()
	for _, s := range svc.subs {
		if s.Used != 3 || !s.ExhaustedAt.Equal(firstExhausted[s.Endpoint]) {
			t.Fatalf("test push changed exhausted quota: used=%d at=%v", s.Used, s.ExhaustedAt)
		}
	}
	svc.mu.Unlock()

	// Failed delivery must not consume quota.
	pushSrv.mu.Lock()
	pushSrv.status = http.StatusInternalServerError
	pushSrv.mu.Unlock()
	subC := newSubForTest(t, srv.URL+"/push/QQuotaTail0003")
	if _, err := svc.addSubscription(subC, "UA", ""); err != nil {
		t.Fatal(err)
	}
	if sent, failed, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 0 || failed != 1 {
		t.Fatalf("failed notify: sent=%d failed=%d", sent, failed)
	}
	svc.mu.Lock()
	if idx := svc.findSubIndexLocked(subC.Endpoint); idx < 0 || svc.subs[idx].Used != 0 || !svc.subs[idx].ExhaustedAt.IsZero() {
		t.Fatalf("failed send consumed quota: %+v", svc.subs[idx])
	}
	svc.mu.Unlock()
	pushSrv.mu.Lock()
	pushSrv.status = http.StatusCreated
	pushSrv.mu.Unlock()

	// Heartbeat needs the session cookie.
	stateBody, _ := json.Marshal(map[string]string{"endpoint": subA.Endpoint})
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(stateBody), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("heartbeat without auth = %d, want 401", code)
	}
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/state", string(stateBody), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("state without auth = %d, want 401", code)
	}

	// Page-online heartbeat refills only the reporting subscription and logs once.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(stateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["replenished"] != true || out["state"] != "active" || out["remaining"].(float64) != 3 || (out["used"] != nil && out["used"].(float64) != 0) || out["quota"].(float64) != 3 {
		t.Fatalf("heartbeat refill: %d %v", code, out)
	}
	if got := logs.last(); !strings.Contains(got, "頁面在線") || !strings.Contains(got, "已補滿此裝置的推播額度") || !strings.Contains(got, "3／3 次") {
		t.Fatalf("heartbeat refill log: %q", got)
	}
	svc.mu.Lock()
	if svc.subs[0].Used != 0 || !svc.subs[0].ExhaustedAt.IsZero() {
		t.Fatalf("heartbeat did not clear quota for reporting device: %+v", svc.subs[0])
	}
	if svc.subs[1].Used != 3 || svc.subs[1].ExhaustedAt.IsZero() {
		t.Fatalf("heartbeat touched another device: %+v", svc.subs[1])
	}
	svc.mu.Unlock()

	// A second heartbeat while full is a silent no-op.
	beforeLogs = logs.count()
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(stateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["replenished"] == true {
		t.Fatalf("heartbeat while full: %d %v", code, out)
	}
	if logs.count() != beforeLogs {
		t.Fatalf("heartbeat while full logged: %v", logs.all()[beforeLogs:])
	}

	// Heartbeat for an unknown endpoint never creates a subscription.
	unk, _ := json.Marshal(map[string]string{"endpoint": srv.URL + "/push/QNotRegistered99"})
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(unk), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["state"] != "none" || out["replenished"] == true {
		t.Fatalf("heartbeat unknown: %d %v", code, out)
	}
	if st := svc.Status(); st.Subscriptions != 3 {
		t.Fatalf("heartbeat created subscriptions: %d", st.Subscriptions)
	}

	// Notification click (service worker, no cookie) refills by ReceiptKey only.
	svc.mu.Lock()
	keyB := ""
	for _, s := range svc.subs {
		if s.Endpoint == subB.Endpoint {
			keyB = s.ReceiptKey
		}
	}
	svc.mu.Unlock()
	if len(keyB) != 32 {
		t.Fatalf("missing receipt key for B: %q", keyB)
	}
	clickBody, _ := json.Marshal(map[string]string{"rid": keyB, "tag": "yev-done-x"})
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/click", string(clickBody), nil)
	if code != http.StatusOK || out["ok"] != true || out["replenished"] != true || out["remaining"].(float64) != 3 || out["state"] != "active" {
		t.Fatalf("click refill: %d %v", code, out)
	}
	if got := logs.last(); !strings.Contains(got, "點開推播通知") || !strings.Contains(got, "已補滿此裝置的推播額度") {
		t.Fatalf("click refill log: %q", got)
	}
	svc.mu.Lock()
	if svc.subs[1].Used != 0 || !svc.subs[1].ExhaustedAt.IsZero() || svc.subs[0].Used != 0 {
		t.Fatalf("click refill wrong state: A=%+v B=%+v", svc.subs[0], svc.subs[1])
	}
	svc.mu.Unlock()
	// Clicking again must not exceed the quota or log again.
	beforeLogs = logs.count()
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/click", string(clickBody), nil)
	if code != http.StatusOK || out["replenished"] == true || out["remaining"].(float64) != 3 {
		t.Fatalf("repeat click: %d %v", code, out)
	}
	if logs.count() != beforeLogs {
		t.Fatalf("repeat click logged: %v", logs.all()[beforeLogs:])
	}
	// Bad click key is rejected.
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/click", `{"rid":"not-a-real-key"}`, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("bad click = %d, want 401", code)
	}

	// A send after replenishment consumes quota normally again.
	svc.Notify(Notification{Title: "done", Body: "y"})
	svc.mu.Lock()
	for _, s := range svc.subs {
		if s.Used != 1 {
			t.Fatalf("used after replenished notify = %d, want 1", s.Used)
		}
	}
	svc.mu.Unlock()
}

func TestPushQuotaTwelveHourExpiryDisabledRecordAndNoAutoRevive(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	logs := &logSink{}
	dir := t.TempDir()
	svc, err := NewWithQuota(dir, 2, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	gw := quotaTestGateway(t, svc)

	subA := newSubForTest(t, srv.URL+"/push/QExpireTail7788")
	quotaTestSubscribe(t, gw.URL, subA)
	if sent, _, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 {
		t.Fatalf("first notify sent=%d", sent)
	}
	if sent, _, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 {
		t.Fatalf("second notify sent=%d", sent)
	}
	svc.mu.Lock()
	exhaustedAt := svc.subs[0].ExhaustedAt
	key := svc.subs[0].ReceiptKey
	svc.mu.Unlock()
	if exhaustedAt.IsZero() || key == "" {
		t.Fatalf("quota not exhausted: %v", exhaustedAt)
	}

	// 11h59m later the subscription is still present and can still be refilled.
	svc.expireSubscriptions(exhaustedAt.Add(quotaExpiry - time.Minute))
	if st := svc.Status(); st.Subscriptions != 1 {
		t.Fatalf("expired too early: %d", st.Subscriptions)
	}
	stateBody, _ := json.Marshal(map[string]string{"endpoint": subA.Endpoint})
	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/state", string(stateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["state"] != "active" || out["exhausted"] != true || out["remaining"].(float64) != 0 || out["exhaustedAt"] == "" {
		t.Fatalf("state while exhausted: %d %v", code, out)
	}

	// At the 12h mark the subscription is removed and recorded with hash + tail only.
	expiredAt := exhaustedAt.Add(quotaExpiry)
	svc.expireSubscriptions(expiredAt)
	if st := svc.Status(); st.Subscriptions != 0 {
		t.Fatalf("subscription not expired at 12h: %d", st.Subscriptions)
	}
	if !logs.contains("12 小時內未補回") || !logs.contains("已自動停用並移除訂閱") || !logs.contains("…Tail7788") {
		t.Fatalf("expiry log missing: %v", logs.all())
	}
	subsRaw, err := os.ReadFile(filepath.Join(dir, "subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(subsRaw), "QExpireTail7788") || strings.TrimSpace(string(subsRaw)) != "[]" {
		t.Fatalf("subscriptions.json still holds expired endpoint: %s", subsRaw)
	}
	disabledRaw, err := os.ReadFile(filepath.Join(dir, "disabled.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(disabledRaw), "QExpireTail7788") {
		t.Fatalf("disabled.json leaked full endpoint: %s", disabledRaw)
	}
	var disabled []DisabledSubscription
	if err := json.Unmarshal(disabledRaw, &disabled); err != nil {
		t.Fatal(err)
	}
	if len(disabled) != 1 || disabled[0].Reason != "quota_expired" || disabled[0].EndpointHash != endpointHash(subA.Endpoint) || !strings.HasSuffix(disabled[0].EndpointTail, "Tail7788") {
		t.Fatalf("disabled record: %+v", disabled)
	}

	// The page still holding this subscription learns it was auto-disabled.
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/state", string(stateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["state"] != "disabled" || out["disabledReason"] != "quota_expired" || out["disabledAt"] == "" || out["remaining"].(float64) != 0 {
		t.Fatalf("state after expiry: %d %v", code, out)
	}
	// Heartbeat can neither refill nor revive a disabled subscription.
	beforeLogs := logs.count()
	code, out = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(stateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["state"] != "disabled" || out["replenished"] == true {
		t.Fatalf("heartbeat after expiry: %d %v", code, out)
	}
	if logs.count() != beforeLogs {
		t.Fatalf("disabled heartbeat logged: %v", logs.all()[beforeLogs:])
	}
	// Old click key no longer works.
	clickBody, _ := json.Marshal(map[string]string{"rid": key})
	code, _ = doJSON(t, http.MethodPost, gw.URL+"/__voice/push/click", string(clickBody), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("click after expiry = %d, want 401", code)
	}
	// Notify has nobody to send to.
	if sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 0 || failed != 0 || gone != 0 {
		t.Fatalf("notify after expiry: %d/%d/%d", sent, failed, gone)
	}

	// Restart keeps the disabled record; nothing is reactivated.
	logs2 := &logSink{}
	svc2, err := NewWithQuota(dir, 2, logs2.logf)
	if err != nil {
		t.Fatal(err)
	}
	if st := svc2.Status(); st.Subscriptions != 0 {
		t.Fatalf("restart revived subscription: %d", st.Subscriptions)
	}
	if svc2.deviceStateLocked(subA.Endpoint, time.Now()).State != "disabled" {
		t.Fatalf("disabled record lost on restart")
	}

	// pushsubscriptionchange for an auto-disabled endpoint must not revive it:
	// the new endpoint is remembered as disabled so the page can explain why.
	newSub := newSubForTest(t, srv.URL+"/push/QExpireNewTail9900")
	st, count, err := svc2.rotateSubscription(subA.Endpoint, newSub, "iPhone Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "disabled" || st.DisabledReason != "quota_expired" || count != 0 {
		t.Fatalf("rotate disabled endpoint: state=%+v count=%d", st, count)
	}
	if svc2.Status().Subscriptions != 0 {
		t.Fatalf("rotate revived disabled endpoint: %d", svc2.Status().Subscriptions)
	}
	if got := svc2.deviceStateLocked(newSub.Endpoint, time.Now()); got.State != "disabled" || got.DisabledReason != "quota_expired" {
		t.Fatalf("new endpoint not remembered as disabled: %+v", got)
	}
	if !logs2.contains("不自動恢復") {
		t.Fatalf("rotate disabled log missing: %v", logs2.all())
	}
	// Rotating an unknown endpoint registers nothing.
	unknownOld := newSubForTest(t, srv.URL+"/push/QUnknownOld123456")
	unknownNew := newSubForTest(t, srv.URL+"/push/QUnknownNew654321")
	st, count, err = svc2.rotateSubscription(unknownOld.Endpoint, unknownNew, "UA", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "none" || count != 0 || svc2.Status().Subscriptions != 0 {
		t.Fatalf("rotate unknown endpoint registered something: %+v %d", st, count)
	}
	if got := svc2.deviceStateLocked(unknownNew.Endpoint, time.Now()); got.State != "none" {
		t.Fatalf("unknown rotate endpoint recorded: %+v", got)
	}

	// Only an explicit enable (subscribe) restores the device with a fresh quota.
	svc2.mu.Lock()
	beforeDisabled := len(svc2.disabled)
	svc2.mu.Unlock()
	if beforeDisabled != 2 {
		t.Fatalf("expected 2 disabled records (old + rotated new), got %d", beforeDisabled)
	}
	if _, err := svc2.addSubscriptionDetailed(newSub, "iPhone Safari", "https://site.example.opentunnel.xyz"); err != nil {
		t.Fatal(err)
	}
	got := svc2.deviceStateLocked(newSub.Endpoint, time.Now())
	if got.State != "active" || got.Used != 0 || got.Remaining != 2 || got.Quota != 2 {
		t.Fatalf("explicit enable did not grant fresh quota: %+v", got)
	}
	svc2.mu.Lock()
	if svc2.findDisabledIndexLocked(newSub.Endpoint) >= 0 {
		t.Fatalf("disabled record not cleared on explicit enable")
	}
	svc2.mu.Unlock()

	// Manual unsubscribe is not recorded as auto-disabled.
	gw2 := quotaTestGateway(t, svc2)
	unsubBody, _ := json.Marshal(map[string]string{"endpoint": newSub.Endpoint})
	code, out = doJSON(t, http.MethodPost, gw2.URL+"/__voice/push/unsubscribe", string(unsubBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["count"].(float64) != 0 {
		t.Fatalf("manual unsubscribe: %d %v", code, out)
	}
	if st := svc2.deviceStateLocked(newSub.Endpoint, time.Now()); st.State != "none" {
		t.Fatalf("manual unsubscribe left disabled record: %+v", st)
	}

	// After the ~30 day retention the disabled record is pruned.
	d := expiredAt.Add(disabledRetention + time.Hour)
	svc2.expireSubscriptions(d)
	svc2.mu.Lock()
	left := len(svc2.disabled)
	svc2.mu.Unlock()
	if left != 0 {
		t.Fatalf("disabled records not pruned after 30 days: %d", left)
	}
}

func TestPushQuotaStartupReconcileAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	dir := t.TempDir()
	legacyLogs := &logSink{}
	svc, err := NewWithQuota(dir, 5, legacyLogs.logf)
	if err != nil {
		t.Fatal(err)
	}
	sub := newSubForTest(t, srv.URL+"/push/QLegacyTail4444")
	if _, err := svc.addSubscriptionDetailed(sub, "UA", ""); err != nil {
		t.Fatal(err)
	}
	// Upgrade from a version without quota fields: used defaults to 0 and the
	// device gets the full quota.
	raw, err := os.ReadFile(filepath.Join(dir, "subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"used"`) || strings.Contains(string(raw), `"exhaustedAt"`) {
		t.Fatalf("fresh subscription unexpectedly stores quota fields: %s", raw)
	}
	if got := svc.deviceStateLocked(sub.Endpoint, time.Now()); got.State != "active" || got.Used != 0 || got.Remaining != 5 || got.Exhausted {
		t.Fatalf("legacy upgrade state: %+v", got)
	}

	// Lowering the quota below the used count starts a fresh 12h window at startup.
	svc.mu.Lock()
	svc.subs[0].Used = 7
	if err := svc.saveSubsLocked(); err != nil {
		svc.mu.Unlock()
		t.Fatal(err)
	}
	svc.mu.Unlock()
	start := time.Now()
	logs := &logSink{}
	svc, err = NewWithQuota(dir, 5, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	ex := svc.subs[0].ExhaustedAt
	svc.mu.Unlock()
	if ex.Before(start.Add(-time.Second)) || ex.After(time.Now().Add(time.Second)) {
		t.Fatalf("reconcile did not stamp ExhaustedAt at startup: %v", ex)
	}
	if !logs.contains("推播額度已用完") || !logs.contains("…Tail4444") {
		t.Fatalf("reconcile exhaustion log missing: %v", logs.all())
	}
	if got := svc.deviceStateLocked(sub.Endpoint, time.Now()); !got.Exhausted || got.Remaining != 0 {
		t.Fatalf("state after lowering quota: %+v", got)
	}

	// Restarting with the same quota keeps the original deadline.
	logs = &logSink{}
	svc, err = NewWithQuota(dir, 5, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	ex2 := svc.subs[0].ExhaustedAt
	svc.mu.Unlock()
	if !ex2.Equal(ex) {
		t.Fatalf("ExhaustedAt reset on restart: %v -> %v", ex, ex2)
	}

	// Raising the quota above the used count clears exhaustion.
	logs = &logSink{}
	svc, err = NewWithQuota(dir, 10, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	subAfter := svc.subs[0]
	svc.mu.Unlock()
	if !subAfter.ExhaustedAt.IsZero() || subAfter.Used != 7 {
		t.Fatalf("raising quota did not clear exhaustion: used=%d at=%v", subAfter.Used, subAfter.ExhaustedAt)
	}
	if got := svc.deviceStateLocked(sub.Endpoint, time.Now()); got.Remaining != 3 || got.Exhausted {
		t.Fatalf("state after raising quota: %+v", got)
	}

	// Lowering the quota to exactly the used count exhausts immediately.
	logs = &logSink{}
	svc, err = NewWithQuota(dir, 7, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	if got := svc.deviceStateLocked(sub.Endpoint, time.Now()); !got.Exhausted || got.Remaining != 0 {
		t.Fatalf("state after lowering quota to used count: %+v", got)
	}

	// A subscription already past 12h at startup is removed immediately.
	svc.mu.Lock()
	svc.subs[0].ExhaustedAt = time.Now().Add(-quotaExpiry - time.Minute)
	if err := svc.saveSubsLocked(); err != nil {
		svc.mu.Unlock()
		t.Fatal(err)
	}
	svc.mu.Unlock()
	logs = &logSink{}
	svc, err = NewWithQuota(dir, 7, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Status().Subscriptions != 0 {
		t.Fatalf("startup did not expire past-due subscription: %d", svc.Status().Subscriptions)
	}
	if got := svc.deviceStateLocked(sub.Endpoint, time.Now()); got.State != "disabled" || got.DisabledReason != "quota_expired" {
		t.Fatalf("startup expiry did not record disabled: %+v", got)
	}
	if !logs.contains("已自動停用並移除訂閱") {
		t.Fatalf("startup expiry log missing: %v", logs.all())
	}

	// Invalid quota values fall back to DefaultQuota.
	for _, bad := range []int{0, -1, 101, 9999} {
		s2, err := NewWithQuota(t.TempDir(), bad, nil)
		if err != nil {
			t.Fatal(err)
		}
		if st := s2.Status(); st.PushQuota != DefaultQuota || s2.client.TTL != pushTTLSeconds {
			t.Fatalf("invalid quota %d: got quota=%d ttl=%d", bad, st.PushQuota, s2.client.TTL)
		}
	}
	// A legacy subscriptions.json without any quota field still loads.
	legacyDir := t.TempDir()
	rawSub, _ := json.Marshal([]StoredSubscription{{Subscription: sub, CreatedAt: time.Now()}})
	if err := os.WriteFile(filepath.Join(legacyDir, "subscriptions.json"), rawSub, 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := New(legacyDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st := s3.Status(); st.Subscriptions != 1 || st.PushQuota != 10 {
		t.Fatalf("legacy subscriptions.json: %+v", st)
	}
	if got := s3.deviceStateLocked(sub.Endpoint, time.Now()); got.State != "active" || got.Remaining != 10 || got.Used != 0 || got.Exhausted {
		t.Fatalf("legacy loaded subscription state: %+v", got)
	}
}

func TestPushRotateActiveCarriesQuota(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	logs := &logSink{}
	svc, err := NewWithQuota(t.TempDir(), 4, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	gw := quotaTestGateway(t, svc)
	oldSub := newSubForTest(t, srv.URL+"/push/rotate-old")
	quotaTestSubscribe(t, gw.URL, oldSub)

	// Use two of four units without exhausting.
	svc.Notify(Notification{Title: "done", Body: "x"})
	svc.Notify(Notification{Title: "done", Body: "x"})
	svc.mu.Lock()
	svc.subs[0].Used = 2
	svc.mu.Unlock()

	// Rotating via HTTP requires the session cookie.
	newSub := newSubForTest(t, srv.URL+"/push/rotate-new")
	rotateBody, _ := json.Marshal(map[string]any{"oldEndpoint": oldSub.Endpoint, "subscription": newSub})
	code, _ := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/rotate", string(rotateBody), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("rotate without auth = %d, want 401", code)
	}
	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/rotate", string(rotateBody), map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["state"] != "active" || out["used"].(float64) != 2 || out["remaining"].(float64) != 2 || out["count"].(float64) != 1 {
		t.Fatalf("rotate active: %d %v", code, out)
	}
	if got := logs.last(); !strings.Contains(got, "推播訂閱已輪替") || !strings.Contains(got, "額度沿用剩 2／4 次") || !strings.Contains(got, "共 1 台") {
		t.Fatalf("rotate log: %q", got)
	}
	// Old endpoint is gone; new endpoint owns the remaining quota.
	if got := svc.deviceStateLocked(oldSub.Endpoint, time.Now()); got.State != "none" {
		t.Fatalf("old endpoint still active: %+v", got)
	}
	if got := svc.deviceStateLocked(newSub.Endpoint, time.Now()); got.State != "active" || got.Used != 2 || got.Remaining != 2 || got.Exhausted {
		t.Fatalf("new endpoint state after rotate: %+v", got)
	}
	// Two more automatic notifications exhaust the rotated subscription.
	if sent, _, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 {
		t.Fatalf("notify after rotate sent=%d", sent)
	}
	if sent, _, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 {
		t.Fatalf("notify after rotate sent=%d", sent)
	}
	if sent, _, _ := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 0 {
		t.Fatalf("exhausted after rotate still sent: %d", sent)
	}
	svc.mu.Lock()
	exhaustedAt := svc.subs[0].ExhaustedAt
	svc.mu.Unlock()
	if exhaustedAt.IsZero() {
		t.Fatal("rotated subscription did not become exhausted")
	}

	// An exhausted-but-not-expired subscription keeps its exhaustion across rotation.
	newer := newSubForTest(t, srv.URL+"/push/rotate-newer")
	st, count, err := svc.rotateSubscription(newSub.Endpoint, newer, "UA", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "active" || st.Exhausted != true || st.Remaining != 0 || count != 1 {
		t.Fatalf("rotate exhausted endpoint: %+v", st)
	}
	svc.mu.Lock()
	kept := svc.subs[0]
	svc.mu.Unlock()
	if kept.Endpoint != newer.Endpoint || kept.Used != 4 || !kept.ExhaustedAt.Equal(exhaustedAt) {
		t.Fatalf("rotation did not carry exhaustion: %+v", kept)
	}

	// Invalid subscription is rejected.
	if _, _, err := svc.rotateSubscription(newer.Endpoint, webpush.Subscription{Endpoint: "http://bad.example/x"}, "", ""); err == nil {
		t.Fatal("rotate accepted an invalid subscription")
	}
}
