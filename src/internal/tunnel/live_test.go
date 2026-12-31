package tunnel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLiveBridge provisions a real tunnel through the hosted OpenTunnel
// service and checks end-to-end public HTTPS forwarding to a local HTTP
// server. It is opt-in because it creates a real tunnel and uses the network:
//
//	$env:OPENTUNNEL_LIVE="1"; go test ./internal/tunnel -run TestLiveBridge -v
func TestLiveBridge(t *testing.T) {
	if os.Getenv("OPENTUNNEL_LIVE") != "1" {
		t.Skip("set OPENTUNNEL_LIVE=1 to run the live OpenTunnel integration test")
	}
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "hello from local xampp-like target\n")
	}))
	defer local.Close()

	root := filepath.Join(t.TempDir(), "YehOpenCodeVoice")
	t.Setenv("YEHOPENCODEVOICE_ROOT", root)
	paths := DefaultPaths()
	if err := EnsureDirs(paths); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Target = strings.TrimPrefix(local.URL, "http://")

	connected := make(chan struct{}, 1)
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		t.Log(line)
		if strings.Contains(line, "Bridge 已連線") {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	}
	logger := NewLogger(paths.LogFile, nil)
	wrapped := func(format string, args ...any) {
		logger.Printf(format, args...)
		logf(format, args...)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	runner := NewRunner(cfg, paths, wrapped)
	go func() { done <- runner.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Log("runner did not stop within 15s")
		}
	}()

	select {
	case <-connected:
	case err := <-done:
		t.Fatalf("runner exited before attach: %v", err)
	case <-time.After(120 * time.Second):
		t.Fatal("timed out waiting for bridge attach")
	}

	urlData, err := os.ReadFile(paths.URLFile)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := strings.TrimSpace(string(urlData))
	publicURL := baseURL
	if !strings.HasPrefix(publicURL, "https://yeh-voice.") {
		t.Fatalf("url.txt does not contain the routed public URL: %q", publicURL)
	}
	t.Logf("public URL: %s", publicURL)

	client := &http.Client{Timeout: 20 * time.Second}
	deadline := time.Now().Add(45 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := client.Get(publicURL)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), "hello from local") {
				t.Logf("live HTTPS forwarding succeeded: %s", strings.TrimSpace(string(body)))
				return
			}
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		} else {
			lastErr = err
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("public request never succeeded: %v", lastErr)
}
