package push

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"yehopencodevoice/internal/opencode"
)

func eventJSON(t *testing.T, typeName string, data map[string]any) opencode.Event {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return opencode.Event{ID: "evt_test", Type: typeName, Data: raw}
}

func TestNotificationWording(t *testing.T) {
	cases := []struct {
		name     string
		ev       opencode.Event
		title    string
		body     string
		kind     string
		tag      string
		session  string
		dedupKey string
	}{
		{
			name:     "completed",
			ev:       eventJSON(t, "session.execution.succeeded", map[string]any{"sessionID": "ses_abc"}),
			title:    "OpenCode",
			body:     "✅ 任務完成",
			kind:     "completed",
			tag:      "yev-done-ses_abc",
			session:  "ses_abc",
			dedupKey: "session.execution.succeeded|ses_abc",
		},
		{
			name:     "failed",
			ev:       eventJSON(t, "session.execution.failed", map[string]any{"sessionID": "ses_abc"}),
			title:    "OpenCode",
			body:     "❌ 執行失敗",
			kind:     "failed",
			tag:      "yev-failed-ses_abc",
			session:  "ses_abc",
			dedupKey: "session.execution.failed|ses_abc",
		},
		{
			name:     "form question",
			ev:       eventJSON(t, "form.created", map[string]any{"form": map[string]any{"id": "frm_1", "sessionID": "ses_abc", "title": "選哪個？"}}),
			title:    "OpenCode",
			body:     "💬 請回答問題",
			kind:     "question",
			tag:      "yev-question-ses_abc",
			session:  "ses_abc",
			dedupKey: "ask|form|frm_1",
		},
		{
			name:     "permission question",
			ev:       eventJSON(t, "permission.asked", map[string]any{"id": "per_1", "sessionID": "ses_abc", "action": "bash", "resources": []string{"ls"}}),
			title:    "OpenCode",
			body:     "💬 請回答問題",
			kind:     "question",
			tag:      "yev-question-ses_abc",
			session:  "ses_abc",
			dedupKey: "ask|permission|per_1",
		},
	}
	for _, tc := range cases {
		n, sessionID, key, window, ok := notificationForEvent(tc.ev)
		if !ok {
			t.Fatalf("%s: event not recognised", tc.name)
		}
		if n.Title != tc.title || n.Body != tc.body || n.Kind != tc.kind || n.Tag != tc.tag || n.SessionID != tc.session {
			t.Fatalf("%s: notification = %+v", tc.name, n)
		}
		if sessionID != tc.session || key != tc.dedupKey || window <= 0 {
			t.Fatalf("%s: session=%q key=%q window=%v", tc.name, sessionID, key, window)
		}
		if n.URL != "/" {
			t.Fatalf("%s: url = %q", tc.name, n.URL)
		}
	}

	if _, _, _, _, ok := notificationForEvent(eventJSON(t, "server.connected", map[string]any{})); ok {
		t.Fatal("unrelated event must not produce a notification")
	}

	tn := testNotification()
	if tn.Title != "OpenCode" || tn.Body != "測試通知" || tn.Kind != "test" || tn.Tag != "yev-test" {
		t.Fatalf("test notification = %+v", tn)
	}
}

func TestQuestionNotificationRespectsForegroundAndQuota(t *testing.T) {
	pushSrv := &fakePushService{}
	srv := httptest.NewServer(pushSrv.handler())
	defer srv.Close()

	svc, err := NewWithQuota(t.TempDir(), 2, (&logSink{}).logf)
	if err != nil {
		t.Fatal(err)
	}
	gw := quotaTestGateway(t, svc)
	sub := newSubForTest(t, srv.URL+"/push/QuestionTail0001")
	quotaTestSubscribe(t, gw.URL, sub)
	used := func() int {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.subs[0].Used
	}

	// Foreground page: a question notification is skipped and costs no quota.
	svc.mu.Lock()
	svc.presence[sub.Endpoint] = time.Now()
	svc.mu.Unlock()
	svc.handleEvent(context.Background(), nil, eventJSON(t, "form.created", map[string]any{
		"form": map[string]any{"id": "frm_fg", "sessionID": "ses_main"},
	}))
	if pushSrv.count() != 0 || used() != 0 {
		t.Fatalf("foreground question was sent or charged: hits=%d used=%d", pushSrv.count(), used())
	}

	// Hidden page: the same prompt type is sent and consumes one quota unit.
	svc.mu.Lock()
	delete(svc.presence, sub.Endpoint)
	svc.mu.Unlock()
	svc.handleEvent(context.Background(), nil, eventJSON(t, "form.created", map[string]any{
		"form": map[string]any{"id": "frm_bg", "sessionID": "ses_main"},
	}))
	if pushSrv.count() != 1 || used() != 1 {
		t.Fatalf("background question: hits=%d used=%d, want 1/1", pushSrv.count(), used())
	}

	// A permission prompt is also a "question" notification, and a repeated
	// prompt id is ignored without spending quota.
	svc.handleEvent(context.Background(), nil, eventJSON(t, "permission.asked", map[string]any{
		"id": "per_bg", "sessionID": "ses_main", "action": "bash", "resources": []string{"ls"},
	}))
	svc.handleEvent(context.Background(), nil, eventJSON(t, "permission.asked", map[string]any{
		"id": "per_bg", "sessionID": "ses_main", "action": "bash", "resources": []string{"ls"},
	}))
	if pushSrv.count() != 2 || used() != 2 {
		t.Fatalf("background permission: hits=%d used=%d, want 2/2", pushSrv.count(), used())
	}
	if st := svc.Status(); st.LastNotifyTitle != "OpenCode" {
		t.Fatalf("LastNotifyTitle = %q, want OpenCode", st.LastNotifyTitle)
	}
}
