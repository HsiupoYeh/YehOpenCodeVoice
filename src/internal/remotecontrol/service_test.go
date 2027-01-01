package remotecontrol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type testServer struct {
	*httptest.Server
	svc      *Service
	token    string
	logsMu   chan string
	logs     []string
	launchCh chan string
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	ts := &testServer{launchCh: make(chan string, 8)}
	dir := t.TempDir()
	svc := New(Options{
		DataDir: dir,
		Session: func(r *http.Request) bool { return r.Header.Get("X-Session") == "ok" },
		Logf: func(format string, args ...any) {
			ts.logs = append(ts.logs, format)
		},
		Launch: func(scriptPath string) error {
			ts.launchCh <- scriptPath
			return nil
		},
		EgoCheck: func() (bool, string) { return true, "0.6.6.32" },
	})
	svc.Publish("127.0.0.1:1")
	ts.svc = svc
	ts.token = svc.cliToken
	ts.Server = httptest.NewServer(svc.Handler())
	t.Cleanup(func() {
		svc.Close()
		ts.Server.Close()
	})
	return ts
}

func (ts *testServer) do(t *testing.T, method, path string, body any, session bool, token bool) (*http.Response, map[string]any) {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if session {
		req.Header.Set("X-Session", "ok")
	}
	if token {
		req.Header.Set("Authorization", "Bearer "+ts.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

var ticketRe = regexp.MustCompile(`ticket=([a-f0-9]+)`)

func (ts *testServer) bridgeTicketFromScript(t *testing.T, scriptPath string) string {
	t.Helper()
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	m := ticketRe.FindSubmatch(raw)
	if len(m) != 2 {
		t.Fatalf("bridge script has no ticket: %s", raw)
	}
	return string(m[1])
}

func (ts *testServer) submit(t *testing.T, space, page string) string {
	t.Helper()
	resp, out := ts.do(t, http.MethodPost, "/__voice/remote/cli/submit", map[string]string{"space": space, "page": page}, false, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("submit status %d: %v", resp.StatusCode, out)
	}
	script, _ := out["bridgePath"].(string)
	if script == "" {
		t.Fatalf("submit missing bridgePath: %v", out)
	}
	return script
}

func wsURL(base, path string) string {
	return "ws" + strings.TrimPrefix(base, "http") + path
}

func dial(t *testing.T, u string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial %s failed (%d): %v", u, status, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readJSON(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text message, got %d", mt)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("json: %v (%s)", err, data)
	}
	return out
}

func TestAuthAndValidation(t *testing.T) {
	ts := newTestServer(t)

	if resp, _ := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, false, false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without session = %d, want 401", resp.StatusCode)
	}
	if resp, _ := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false); resp.StatusCode != http.StatusOK {
		t.Fatalf("status with session = %d, want 200", resp.StatusCode)
	}
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/cli/submit", map[string]string{"space": "s", "page": "p1"}, true, false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("submit without CLI token = %d, want 401", resp.StatusCode)
	}
	for _, c := range []struct{ space, page string }{
		{"", "p1"}, {"s", ""}, {"s", "page1"}, {"s", "p0x"}, {"bad space", "p1"}, {"s/x", "p1"},
	} {
		resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/cli/submit", map[string]string{"space": c.space, "page": c.page}, false, true)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("submit %+v = %d, want 400", c, resp.StatusCode)
		}
	}
	// Ticket needs a ready session.
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false); resp.StatusCode != http.StatusConflict {
		t.Fatalf("ticket without session = %d, want 409", resp.StatusCode)
	}
}

func TestStatusReportsEgoInstalled(t *testing.T) {
	ts := newTestServer(t)
	_, st := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
	if st["egoInstalled"] != true || st["egoVersion"] != "0.6.6.32" {
		t.Fatalf("status ego fields = %v", st)
	}

	// Simulate a machine without ego lite at the default install location:
	// status must still succeed and report egoInstalled=false with no version.
	var logged []string
	svc := New(Options{
		DataDir:  t.TempDir(),
		Session:  func(r *http.Request) bool { return r.Header.Get("X-Session") == "ok" },
		Launch:   func(string) error { return nil },
		EgoCheck: func() (bool, string) { return false, "" },
		Logf: func(format string, args ...any) {
			logged = append(logged, fmt.Sprintf(format, args...))
		},
	})
	if err := svc.Publish("127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(func() {
		svc.Close()
		srv.Close()
	})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/__voice/remote/status", nil)
	req.Header.Set("X-Session", "ok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status without ego = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["egoInstalled"] != false || out["egoVersion"] != "" {
		t.Fatalf("status without ego = %v", out)
	}
	if out["ready"] != false {
		t.Fatalf("status without ego ready = %v", out["ready"])
	}
	found := false
	for _, line := range logged {
		if strings.Contains(line, "未偵測到 ego lite") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing ego warning log: %v", logged)
	}
}

func TestStatusPublishAndClose(t *testing.T) {
	ts := newTestServer(t)
	infoPath := filepath.Join(ts.svc.opts.DataDir, "engine.json")
	raw, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("engine.json not written: %v", err)
	}
	var info engineInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.Token != ts.token || info.URL == "" {
		t.Fatalf("engine.json = %s (%v)", raw, err)
	}
	ts.svc.Close()
	if _, err := os.Stat(infoPath); !os.IsNotExist(err) {
		t.Fatalf("engine.json should be removed on Close, stat err=%v", err)
	}
}

func TestSubmitBridgeViewerReclaimFlow(t *testing.T) {
	ts := newTestServer(t)
	script := ts.submit(t, "yeh-space", "p1")
	ticket := ts.bridgeTicketFromScript(t, script)

	// Not ready yet.
	_, st := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
	if st["ready"] != false {
		t.Fatalf("status before bridge ready = %v", st)
	}
	// Wrong bridge ticket is rejected.
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL(ts.URL, "/__voice/remote/bridge?ticket=deadbeef"), nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad bridge ticket should be 403, err=%v", err)
	}

	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket))
	bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"登入頁"}`))

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, st = ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
		if st["ready"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge never became ready: %v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st["title"] != "登入頁" {
		t.Fatalf("status title = %v", st["title"])
	}

	// Viewer ticket is one-time.
	resp, tk := ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ticket = %d: %v", resp.StatusCode, tk)
	}
	viewerTicket, _ := tk["ticket"].(string)
	viewer := dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+viewerTicket))
	stateMsg := readJSON(t, viewer)
	if stateMsg["type"] != "state" || stateMsg["title"] != "登入頁" {
		t.Fatalf("viewer first message = %v", stateMsg)
	}
	// Bridge receives start.
	startMsg := readJSON(t, bridge)
	if startMsg["type"] != "start" {
		t.Fatalf("bridge start = %v", startMsg)
	}

	// Frames from the bridge reach the viewer as binary.
	frame := []byte{0xff, 0xd8, 0xff, 0xd9}
	if err := bridge.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatal(err)
	}
	_ = viewer.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, got, err := viewer.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(got) != string(frame) {
		t.Fatalf("viewer frame mt=%d len=%d err=%v", mt, len(got), err)
	}

	// Input from the viewer is forwarded to the bridge.
	if err := viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","kind":"touchStart","x":10,"y":20}`)); err != nil {
		t.Fatal(err)
	}
	inMsg := readJSON(t, bridge)
	if inMsg["type"] != "input" || inMsg["kind"] != "touchStart" || inMsg["x"] != float64(10) || inMsg["y"] != float64(20) {
		t.Fatalf("bridge input = %v", inMsg)
	}
	// Invalid input is dropped.
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","kind":"key","key":"F13"}`))
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","kind":"insertText","text":"hello"}`))
	inMsg = readJSON(t, bridge)
	if inMsg["kind"] != "insertText" || inMsg["text"] != "hello" {
		t.Fatalf("bridge input after invalid = %v", inMsg)
	}

	// Reclaim: viewer gets ended, bridge gets reclaim, status clears.
	done := make(chan struct{})
	go func() {
		resp, out := ts.do(t, http.MethodPost, "/__voice/remote/cli/reclaim", nil, false, true)
		if resp.StatusCode != http.StatusOK || out["ok"] != true {
			t.Errorf("reclaim = %d %v", resp.StatusCode, out)
		}
		close(done)
	}()
	var gotEnded, gotReclaim bool
	_ = viewer.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !gotEnded {
		_, data, err := viewer.ReadMessage()
		if err != nil {
			break
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "ended" {
			if m["reason"] != "reclaimed" {
				t.Fatalf("ended reason = %v", m["reason"])
			}
			gotEnded = true
		}
	}
	if !gotEnded {
		t.Fatal("viewer did not receive ended")
	}
	_ = bridge.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !gotReclaim {
		_, data, err := bridge.ReadMessage()
		if err != nil {
			t.Fatalf("bridge did not receive reclaim: %v", err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "reclaim" {
			gotReclaim = true
		}
	}
	// Bridge acknowledges and closes.
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"reclaimed"}`))
	_ = bridge.Close()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("reclaim did not return promptly")
	}
	_, st = ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
	if st["ready"] != false {
		t.Fatalf("status after reclaim = %v", st)
	}

	// Reclaim with nothing pending still succeeds.
	if resp, out := ts.do(t, http.MethodPost, "/__voice/remote/cli/reclaim", nil, false, true); resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("idle reclaim = %d %v", resp.StatusCode, out)
	}
}

func TestBrowserNavigationControls(t *testing.T) {
	ts := newTestServer(t)
	script := ts.submit(t, "space-nav", "p1")
	ticket := ts.bridgeTicketFromScript(t, script)
	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket))
	bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"首頁","url":"https://example.com/","canBack":false,"canForward":true}`))
	waitReady(t, ts, true)

	resp, tk := ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ticket = %d: %v", resp.StatusCode, tk)
	}
	viewerTicket, _ := tk["ticket"].(string)
	viewer := dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+viewerTicket))
	stateMsg := readJSON(t, viewer)
	if stateMsg["type"] != "state" || stateMsg["title"] != "首頁" || stateMsg["url"] != "https://example.com/" || stateMsg["canBack"] != false || stateMsg["canForward"] != true {
		t.Fatalf("viewer state with nav = %v", stateMsg)
	}
	if startMsg := readJSON(t, bridge); startMsg["type"] != "start" {
		t.Fatalf("bridge start = %v", startMsg)
	}

	// Bridge reports URL / history changes; viewer's custom address bar gets them.
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","title":"第二頁","url":"https://example.com/two","canBack":true,"canForward":false}`))
	navMsg := readJSON(t, viewer)
	if navMsg["type"] != "nav" || navMsg["title"] != "第二頁" || navMsg["url"] != "https://example.com/two" || navMsg["canBack"] != true || navMsg["canForward"] != false {
		t.Fatalf("viewer nav update = %v", navMsg)
	}

	// Back / reload / goto from the viewer are forwarded to the bridge.
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"back"}`))
	if m := readJSON(t, bridge); m["type"] != "nav" || m["action"] != "back" {
		t.Fatalf("bridge back = %v", m)
	}
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"reload"}`))
	if m := readJSON(t, bridge); m["type"] != "nav" || m["action"] != "reload" {
		t.Fatalf("bridge reload = %v", m)
	}
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"goto","url":"https://example.org/path?q=1"}`))
	if m := readJSON(t, bridge); m["type"] != "nav" || m["action"] != "goto" || m["url"] != "https://example.org/path?q=1" {
		t.Fatalf("bridge goto = %v", m)
	}
	// Unsafe URL schemes and unknown actions are dropped.
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"goto","url":"javascript:alert(1)"}`))
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"goto","url":"file:///C:/Windows/win.ini"}`))
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"jump"}`))
	_ = viewer.WriteMessage(websocket.TextMessage, []byte(`{"type":"nav","action":"forward"}`))
	if m := readJSON(t, bridge); m["type"] != "nav" || m["action"] != "forward" {
		t.Fatalf("bridge after invalid nav = %v", m)
	}

	// A later viewer connection still receives the latest URL / history flags.
	resp, tk = ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second ticket = %d: %v", resp.StatusCode, tk)
	}
	viewerTicket2, _ := tk["ticket"].(string)
	viewer2 := dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+viewerTicket2))
	stateMsg2 := readJSON(t, viewer2)
	if stateMsg2["url"] != "https://example.com/two" || stateMsg2["title"] != "第二頁" || stateMsg2["canBack"] != true {
		t.Fatalf("second viewer state = %v", stateMsg2)
	}
}

func TestSecondSubmitReplacesPending(t *testing.T) {
	ts := newTestServer(t)
	script1 := ts.submit(t, "space-a", "p1")
	ticket1 := ts.bridgeTicketFromScript(t, script1)
	bridge1 := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket1))
	bridge1.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"第一頁"}`))
	waitReady(t, ts, true)

	script2 := ts.submit(t, "space-b", "p2")
	// Old bridge is told to reclaim.
	_ = bridge1.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotReclaim := false
	for !gotReclaim {
		_, data, err := bridge1.ReadMessage()
		if err != nil {
			t.Fatalf("old bridge did not get reclaim: %v", err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "reclaim" {
			gotReclaim = true
		}
	}
	// Old bridge ticket is no longer usable, new one is.
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket1), nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("old bridge ticket should be rejected")
	}
	ticket2 := ts.bridgeTicketFromScript(t, script2)
	bridge2 := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket2))
	bridge2.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"第二頁"}`))
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, st := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
		if st["ready"] == true && st["title"] == "第二頁" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second bridge not ready: %v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitReady(t *testing.T, ts *testServer, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, st := ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
		if (st["ready"] == true) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status ready != %v: %v", want, st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBridgeClosedClearsSession(t *testing.T) {
	ts := newTestServer(t)
	script := ts.submit(t, "space-a", "p1")
	ticket := ts.bridgeTicketFromScript(t, script)
	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket))
	bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"頁面"}`))
	waitReady(t, ts, true)
	resp, tk := ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ticket failed: %v", tk)
	}
	viewer := dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+tk["ticket"].(string)))
	_ = readJSON(t, viewer)
	_ = readJSON(t, bridge) // start

	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"closed","error":"page closed"}`))
	_ = viewer.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotEnded := false
	for !gotEnded {
		_, data, err := viewer.ReadMessage()
		if err != nil {
			break
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "ended" {
			gotEnded = true
		}
	}
	if !gotEnded {
		t.Fatal("viewer did not get ended when page closed")
	}
	waitReady(t, ts, false)
}

func TestOfferKeepsOnlyLatestFrame(t *testing.T) {
	v := &viewerConn{frames: make(chan []byte, 1), texts: make(chan []byte, 16), closed: make(chan struct{})}
	v.offer([]byte("old"))
	v.offer([]byte("new"))
	if got := string(<-v.frames); got != "new" {
		t.Fatalf("latest frame = %q, want new", got)
	}
	if len(v.frames) != 0 {
		t.Fatal("frames should not queue")
	}
}

func waitLaunch(t *testing.T, ts *testServer) string {
	t.Helper()
	select {
	case p := <-ts.launchCh:
		return p
	case <-time.After(4 * time.Second):
		t.Fatal("reset did not launch a bridge")
		return ""
	}
}

func waitStatus(t *testing.T, ts *testServer, cond func(st map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	var st map[string]any
	for {
		_, st = ts.do(t, http.MethodGet, "/__voice/remote/status", nil, true, false)
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("status condition not met: %v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readUntilType(t *testing.T, conn *websocket.Conn, want string) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %q: %v", want, err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == want {
			return m
		}
	}
}

func TestBrowserResetFlow(t *testing.T) {
	ts := newTestServer(t)
	script1 := ts.submit(t, "space-a", "p1")
	bridge1 := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ts.bridgeTicketFromScript(t, script1)))
	_ = bridge1.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"原本頁面"}`))
	waitReady(t, ts, true)
	resp, tk := ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ticket failed: %v", tk)
	}
	viewer := dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+tk["ticket"].(string)))
	_ = readJSON(t, viewer)  // state
	_ = readJSON(t, bridge1) // start

	// Reset requires browser auth and POST.
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, false, false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reset without session = %d, want 401", resp.StatusCode)
	}
	if resp, _ := ts.do(t, http.MethodGet, "/__voice/remote/reset", nil, true, false); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET reset = %d, want 405", resp.StatusCode)
	}

	resp, out := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK || out["ok"] != true || out["resetting"] != true {
		t.Fatalf("reset = %d %v", resp.StatusCode, out)
	}
	// A second reset while the first is running is rejected.
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, true, false); resp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent reset = %d, want 409", resp.StatusCode)
	}
	// Viewer is told the remote view is paused; bridge gets reclaim.
	ended := readUntilType(t, viewer, "ended")
	if ended["reason"] != "resetting" {
		t.Fatalf("ended reason = %v", ended["reason"])
	}
	_ = readUntilType(t, bridge1, "reclaim")
	// While the old bridge has not acknowledged, reset is still in progress.
	st := waitStatus(t, ts, func(st map[string]any) bool { return st["resetting"] == true })
	if st["ready"] != false {
		t.Fatalf("status during reset = %v", st)
	}
	// CLI submit is refused while resetting.
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/cli/submit", map[string]string{"space": "space-a", "page": "p1"}, false, true); resp.StatusCode != http.StatusConflict {
		t.Fatalf("CLI submit during reset = %d, want 409", resp.StatusCode)
	}
	_ = bridge1.WriteMessage(websocket.TextMessage, []byte(`{"type":"reclaimed"}`))
	_ = bridge1.Close()

	script2 := waitLaunch(t, ts)
	raw, err := os.ReadFile(script2)
	if err != nil {
		t.Fatalf("new bridge script: %v", err)
	}
	if !strings.Contains(string(raw), `"space":"space-a"`) || !strings.Contains(string(raw), `"page":"p1"`) {
		t.Fatalf("new bridge script did not keep Space/page: %s", raw)
	}
	waitStatus(t, ts, func(st map[string]any) bool { return st["resetting"] == false })

	bridge2 := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ts.bridgeTicketFromScript(t, script2)))
	_ = bridge2.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"重新調整後"}`))
	st = waitStatus(t, ts, func(st map[string]any) bool { return st["ready"] == true })
	if st["title"] != "重新調整後" || st["resetting"] != false {
		t.Fatalf("status after reset = %v", st)
	}
	// Fresh viewer ticket works after the reset.
	resp, tk = ts.do(t, http.MethodPost, "/__voice/remote/ticket", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ticket after reset = %d %v", resp.StatusCode, tk)
	}
	_ = dial(t, wsURL(ts.URL, "/__voice/remote/ws?ticket="+tk["ticket"].(string)))
	_ = readUntilType(t, bridge2, "start")

	found := false
	for _, f := range ts.logs {
		if f == "遠端控制：使用者要求重新調整遠端畫面" {
			found = true
		}
	}
	if !found {
		t.Fatalf("reset log missing: %v", ts.logs)
	}
}

func TestResetWithoutSession(t *testing.T) {
	ts := newTestServer(t)
	if resp, _ := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, true, false); resp.StatusCode != http.StatusConflict {
		t.Fatalf("reset without session = %d, want 409", resp.StatusCode)
	}
}

func TestResetPageMissingReportsError(t *testing.T) {
	ts := newTestServer(t)
	script := ts.submit(t, "space-a", "p1")
	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ts.bridgeTicketFromScript(t, script)))
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"頁面"}`))
	waitReady(t, ts, true)

	resp, out := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("reset = %d %v", resp.StatusCode, out)
	}
	_ = readUntilType(t, bridge, "reclaim")
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"reclaimed"}`))
	_ = bridge.Close()

	script2 := waitLaunch(t, ts)
	bridge2 := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ts.bridgeTicketFromScript(t, script2)))
	_ = bridge2.WriteMessage(websocket.TextMessage, []byte(`{"type":"failed","error":"page closed"}`))
	st := waitStatus(t, ts, func(st map[string]any) bool { return st["resetting"] == false && st["error"] != nil })
	if st["ready"] != false {
		t.Fatalf("status after failed reset = %v", st)
	}
	if msg, _ := st["error"].(string); !strings.Contains(msg, "page closed") {
		t.Fatalf("error should include bridge detail: %v", st["error"])
	}
}

func TestResetLaunchFailureReportsError(t *testing.T) {
	ts := &testServer{launchCh: make(chan string, 2)}
	svc := New(Options{
		DataDir: t.TempDir(),
		Session: func(r *http.Request) bool { return r.Header.Get("X-Session") == "ok" },
		Launch: func(string) error {
			return os.ErrInvalid
		},
	})
	svc.Publish("127.0.0.1:1")
	ts.svc = svc
	ts.token = svc.cliToken
	ts.Server = httptest.NewServer(svc.Handler())
	t.Cleanup(func() {
		svc.Close()
		ts.Server.Close()
	})

	script := ts.submit(t, "space-a", "p1")
	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ts.bridgeTicketFromScript(t, script)))
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"頁面"}`))
	waitReady(t, ts, true)

	resp, out := ts.do(t, http.MethodPost, "/__voice/remote/reset", map[string]string{}, true, false)
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("reset = %d %v", resp.StatusCode, out)
	}
	_ = readUntilType(t, bridge, "reclaim")
	_ = bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"reclaimed"}`))
	_ = bridge.Close()
	st := waitStatus(t, ts, func(st map[string]any) bool { return st["resetting"] == false && st["error"] != nil })
	if msg, _ := st["error"].(string); !strings.Contains(msg, "無法重新啟動遠端畫面") {
		t.Fatalf("launch failure error = %v", st["error"])
	}
}

func TestNoPayloadLogged(t *testing.T) {
	ts := newTestServer(t)
	script := ts.submit(t, "space-a", "p1")
	ticket := ts.bridgeTicketFromScript(t, script)
	bridge := dial(t, wsURL(ts.URL, "/__voice/remote/bridge?ticket="+ticket))
	bridge.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","title":"secret-title-should-not-be-logged"}`))
	waitReady(t, ts, true)
	// All log format strings must be state-only messages; no title/url/input.
	for _, f := range ts.logs {
		if strings.Contains(f, "secret-title") || strings.Contains(f, "http") {
			t.Fatalf("log contains payload: %q", f)
		}
	}
}
