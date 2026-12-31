package gateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryRouteBypassesProxyAndNeedsNoStore(t *testing.T) {
	upstreamHit := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit = true
		http.Error(w, "upstream should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	// Without a handler the /__recovery/ prefix is a local 404, never proxied.
	gw, err := New(Config{Listen: "127.0.0.1:0", UpstreamURL: upstream.URL})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	gwSrv := httptest.NewServer(gw.Handler())
	req, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/__recovery/status", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d want 404", resp.StatusCode)
	}
	gwSrv.Close()
	if upstreamHit {
		t.Fatal("upstream was called for /__recovery/ route without handler")
	}

	// With a handler, the gateway forwards the path untouched and does not
	// wrap or cache the response; the handler's no-store header survives.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	})
	gw2, err := New(Config{Listen: "127.0.0.1:0", UpstreamURL: upstream.URL, RecoveryHandler: h})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	gwSrv2 := httptest.NewServer(gw2.Handler())
	t.Cleanup(gwSrv2.Close)
	for _, path := range []string{"/__recovery/status", "/__recovery/challenge", "/__recovery/slider", "/__recovery/send", "/__recovery/verify", "/__recovery/ad/ad-320x180.png", "/__recovery/other"} {
		resp, err := http.Get(gwSrv2.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"path":"`+path+`"`) {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s Cache-Control=%q", path, got)
		}
	}
	if upstreamHit {
		t.Fatal("upstream was called for /__recovery/ route with handler")
	}
}

func TestProxyProtocolListenerGivesVisitorIP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected upstream call", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	gw, err := New(Config{
		Listen:      "127.0.0.1:0",
		UpstreamURL: upstream.URL,
		RecoveryHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.RemoteAddr)
		}),
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	if err := gw.Start(); err != nil {
		t.Fatalf("gateway.Start: %v", err)
	}
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })

	readBody := func(request string) string {
		t.Helper()
		conn, err := net.Dial("tcp", gw.Addr())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatalf("write: %v", err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.StatusCode, body)
		}
		return strings.TrimSpace(string(body))
	}

	proxied := readBody("PROXY TCP4 203.0.113.7 127.0.0.1 4567 8099\r\n" +
		"GET /__recovery/status HTTP/1.1\r\nHost: public.example\r\nConnection: close\r\n\r\n")
	if proxied != "203.0.113.7:4567" {
		t.Fatalf("proxied RemoteAddr=%q want 203.0.113.7:4567", proxied)
	}

	direct := readBody("GET /__recovery/status HTTP/1.1\r\nHost: public.example\r\nConnection: close\r\n\r\n")
	host, _, err := net.SplitHostPort(direct)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		t.Fatalf("direct RemoteAddr=%q want loopback", direct)
	}
}
