package push

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"yehopencodevoice/internal/webpush"
)

// A visible page's heartbeat suppresses automatic notifications for that
// device only, without consuming its quota. Hidden or stale reports make the
// device eligible again, and explicit test notifications are never suppressed.
func TestPushAutoNotifySkipsForegroundPageOnly(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	svc, err := NewWithQuota(t.TempDir(), 2, (&logSink{}).logf)
	if err != nil {
		t.Fatal(err)
	}
	gw := quotaTestGateway(t, svc)
	subA := newSubForTest(t, srv.URL+"/push/QPresenceTail0001")
	subB := newSubForTest(t, srv.URL+"/push/QPresenceTail0002")
	quotaTestSubscribe(t, gw.URL, subA)
	quotaTestSubscribe(t, gw.URL, subB)

	heartbeat := func(sub webpush.Subscription, foreground bool) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"endpoint": sub.Endpoint, "foreground": foreground})
		code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/heartbeat", string(body), map[string]string{"X-Test-Auth": "ok"})
		if code != http.StatusOK || out["ok"] != true || out["state"] != "active" {
			t.Fatalf("heartbeat foreground=%v: %d %v", foreground, code, out)
		}
		return out
	}
	usage := func() (a, b int) {
		t.Helper()
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.subs[svc.findSubIndexLocked(subA.Endpoint)].Used,
			svc.subs[svc.findSubIndexLocked(subB.Endpoint)].Used
	}

	// A reports a visible page; B does not report at all.
	heartbeat(subA, true)
	if sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 || failed != 0 || gone != 0 {
		t.Fatalf("foreground skip notify: sent=%d failed=%d gone=%d", sent, failed, gone)
	}
	if hits := pushSrv.count(); hits != 1 {
		t.Fatalf("push hits = %d, want 1 (only background device B)", hits)
	}
	if a, b := usage(); a != 0 || b != 1 {
		t.Fatalf("usage after foreground skip = A:%d B:%d, want A:0 B:1 (no quota used for A)", a, b)
	}

	// Explicit test notifications still reach every subscribed device,
	// including one whose page is in the foreground, without touching quota.
	code, out := doJSON(t, http.MethodPost, gw.URL+"/__voice/push/test", "", map[string]string{"X-Test-Auth": "ok"})
	if code != http.StatusOK || out["ok"] != true || out["sent"].(float64) != 2 {
		t.Fatalf("test notification while foreground: %d %v", code, out)
	}
	if hits := pushSrv.count(); hits != 3 {
		t.Fatalf("push hits after test notification = %d, want 3", hits)
	}
	if a, b := usage(); a != 0 || b != 1 {
		t.Fatalf("test notification changed quota: A:%d B:%d", a, b)
	}

	// A goes to the background: its hidden heartbeat clears the suppression.
	heartbeat(subA, false)
	if sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 2 || failed != 0 || gone != 0 {
		t.Fatalf("background notify: sent=%d failed=%d gone=%d", sent, failed, gone)
	}
	if hits := pushSrv.count(); hits != 5 {
		t.Fatalf("push hits after background notify = %d, want 5", hits)
	}
	if a, b := usage(); a != 1 || b != 2 {
		t.Fatalf("usage after background notify = A:%d B:%d, want A:1 B:2", a, b)
	}

	// A stale foreground report (older than the TTL) no longer suppresses.
	// B is exhausted, so only A should be eligible.
	heartbeat(subA, true)
	svc.mu.Lock()
	svc.presence[subA.Endpoint] = time.Now().Add(-foregroundTTL - time.Second)
	svc.mu.Unlock()
	if sent, failed, gone := svc.Notify(Notification{Title: "done", Body: "x"}); sent != 1 || failed != 0 || gone != 0 {
		t.Fatalf("stale foreground notify: sent=%d failed=%d gone=%d", sent, failed, gone)
	}
	if hits := pushSrv.count(); hits != 6 {
		t.Fatalf("push hits after stale presence = %d, want 6", hits)
	}
	if a, b := usage(); a != 1 || b != 2 {
		// The foreground heartbeat just refilled A (1 -> 0); the stale-TTL
		// notification then consumed one unit again (0 -> 1).
		t.Fatalf("usage after stale presence = A:%d B:%d, want A:1 B:2", a, b)
	}
	svc.mu.Lock()
	_, stillPresent := svc.presence[subA.Endpoint]
	svc.mu.Unlock()
	if stillPresent {
		t.Fatalf("expired foreground entry was not pruned")
	}
}
