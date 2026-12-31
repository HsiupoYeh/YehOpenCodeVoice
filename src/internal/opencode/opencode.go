// Package opencode discovers the user's OpenCode background server and talks
// to its local HTTP API (pairing, info). It never starts or reconfigures the
// OpenCode server; it attaches to the shared service the desktop app / CLI
// already uses.
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Service is the registration written by OpenCode's shared background service.
type Service struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Password string `json:"password"`
	File     string `json:"-"`
}

// DefaultServiceFiles returns candidate registration files in priority order.
func DefaultServiceFiles() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	var files []string
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		files = append(files, filepath.Join(state, "opencode", "service.json"))
	}
	files = append(files,
		filepath.Join(home, ".local", "state", "opencode", "service.json"),
		filepath.Join(home, ".config", "opencode", "service.json"),
	)
	if config := os.Getenv("XDG_CONFIG_HOME"); config != "" {
		files = append(files, filepath.Join(config, "opencode", "service.json"))
	}
	return files
}

// Discover reads the OpenCode service registration. An explicit file path
// (from config.json) takes priority; otherwise the standard locations are
// probed. The state file carries url + password; the config file is used only
// as a fallback and usually lacks the URL.
func Discover(explicitFile string) (Service, error) {
	var candidates []string
	if explicitFile = strings.TrimSpace(explicitFile); explicitFile != "" {
		candidates = append(candidates, explicitFile)
	}
	candidates = append(candidates, DefaultServiceFiles()...)

	var firstErr error
	for _, file := range candidates {
		data, err := os.ReadFile(file)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var svc Service
		if err := json.Unmarshal(data, &svc); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("解析 %s 失敗：%w", file, err)
			}
			continue
		}
		svc.URL = strings.TrimRight(strings.TrimSpace(svc.URL), "/")
		svc.Password = strings.TrimSpace(svc.Password)
		svc.File = file
		if svc.URL == "" || svc.Password == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s 缺少 url 或 password", file)
			}
			continue
		}
		return svc, nil
	}
	if firstErr == nil {
		firstErr = errors.New("找不到 OpenCode 背景服務設定（請先開啟 OpenCode 桌面版）")
	}
	return Service{}, fmt.Errorf("找不到 OpenCode 背景服務：%w", firstErr)
}

// Client talks to one OpenCode server with its loopback password.
type Client struct {
	BaseURL  string
	Password string
	HTTP     *http.Client
}

// NewClient builds a client from the discovered service.
func NewClient(svc Service) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(svc.URL, "/"),
		Password: svc.Password,
		HTTP: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				Proxy:               nil,
				MaxIdleConns:        8,
				IdleConnTimeout:     60 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
			},
		},
	}
}

// WithCredentials overrides the discovered values with explicit config values.
func NewClientRaw(baseURL, password string) *Client {
	return NewClient(Service{URL: baseURL, Password: password})
}

type requestError struct {
	status int
	body   string
}

func (e *requestError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("OpenCode 回應 HTTP %d", e.status)
	}
	return fmt.Sprintf("OpenCode 回應 HTTP %d：%s", e.status, e.body)
}

func (c *Client) do(ctx context.Context, method, path string) (*http.Response, error) {
	if c == nil || c.BaseURL == "" {
		return nil, errors.New("尚未設定 OpenCode 服務位址")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("opencode", c.Password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "YehOpenCodeVoice")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("連線 OpenCode（%s）失敗：%w", c.BaseURL, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := readLimited(resp.Body, 2048)
		_ = resp.Body.Close()
		return nil, &requestError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	return resp, nil
}

// Info is the subset of /api/info used by the control panel.
type Info struct {
	Version  string   `json:"version"`
	PID      int      `json:"pid"`
	Hostname string   `json:"hostname"`
	URLs     []string `json:"urls"`
}

// Info calls GET /api/info and verifies the password/connection.
func (c *Client) Info(ctx context.Context) (Info, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/info")
	if err != nil {
		return Info{}, err
	}
	defer resp.Body.Close()
	var info Info
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return Info{}, fmt.Errorf("解析 OpenCode /api/info 失敗：%w", err)
	}
	return info, nil
}

func readLimited(r interface{ Read([]byte) (int, error) }, max int) ([]byte, error) {
	buf := make([]byte, 0, 256)
	tmp := make([]byte, 1024)
	for len(buf) < max {
		n, err := r.Read(tmp)
		if n > 0 {
			remaining := max - len(buf)
			if n > remaining {
				n = remaining
			}
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			return buf, err
		}
	}
	return buf, nil
}
