// Package recovery implements the optional "verification code pairing"
// recovery flow: an unpaired device completes a host-generated slider
// verification (shown below a static ad image), the host posts a short
// one-time verification code to the owner's private Discord channel through a
// webhook, and only after that code is verified does the host ask OpenCode
// for a fresh one-time pairing link.
package recovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// FileName is stored next to config.json inside the installation's
	// config directory. It is never part of the repository, backups or logs.
	FileName = "recovery.json"
)

var webhookPathPattern = regexp.MustCompile(`^/api/webhooks/[0-9]{5,25}/[A-Za-z0-9._-]{10,200}$`)

// Settings is the persisted configuration stored in config\recovery.json.
// The Discord webhook URL has to be stored in clear text because the host
// must call it. Older files may still contain password fields; those are
// ignored on load and dropped the next time the file is saved.
type Settings struct {
	Enabled    bool   `json:"enabled"`
	WebhookURL string `json:"webhookUrl,omitempty"`
}

// SettingsPath returns the recovery settings file for a config directory.
func SettingsPath(configDir string) string {
	return filepath.Join(configDir, FileName)
}

// ValidWebhookURL validates a Discord webhook URL and returns its trimmed
// form. Only the standard Discord webhook URL shape is accepted.
func ValidWebhookURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("請貼上 Discord Webhook URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("Webhook URL 格式不符，應為 https://discord.com/api/webhooks/<id>/<token>")
	}
	switch strings.ToLower(u.Hostname()) {
	case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
	default:
		return "", errors.New("Webhook URL 格式不符，應為 https://discord.com/api/webhooks/<id>/<token>")
	}
	if u.Port() != "" || !webhookPathPattern.MatchString(u.Path) {
		return "", errors.New("Webhook URL 格式不符，應為 https://discord.com/api/webhooks/<id>/<token>")
	}
	return trimmed, nil
}

// Active reports whether the feature is enabled and completely configured.
// This is the single source of truth shared by the GUI status row, the
// gateway endpoints and the web panel.
func (s Settings) Active() bool {
	if !s.Enabled {
		return false
	}
	_, err := ValidWebhookURL(s.WebhookURL)
	return err == nil
}

// StatusText describes the effective state for the EXE control panel.
func (s Settings) StatusText() string {
	hasWebhook := strings.TrimSpace(s.WebhookURL) != ""
	switch {
	case s.Active():
		return "已啟用"
	case !s.Enabled && !hasWebhook:
		return "未啟用（尚未設定）"
	case !s.Enabled:
		return "未啟用（已停用）"
	case !hasWebhook:
		return "未啟用（尚未設定完成：缺 Webhook）"
	default:
		return "未啟用（Webhook URL 格式不符）"
	}
}

// LoadFile reads recovery.json. A missing file is reported as empty settings
// (fresh install), never as an error. Unknown legacy fields are ignored.
func LoadFile(path string) (Settings, error) {
	var s Settings
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, fmt.Errorf("讀取 recovery.json 失敗：%w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return Settings{}, errors.New("recovery.json 格式錯誤")
	}
	s.WebhookURL = strings.TrimSpace(s.WebhookURL)
	return s, nil
}

// SaveFile atomically replaces recovery.json with 0600 permissions.
func SaveFile(path string, s Settings) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("建立設定資料夾失敗：%w", err)
	}
	s.WebhookURL = strings.TrimSpace(s.WebhookURL)
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("編碼設定失敗：%w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".recovery-*.tmp")
	if err != nil {
		return fmt.Errorf("建立暫存設定檔失敗：%w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("設定檔案權限失敗：%w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("寫入設定檔失敗：%w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("寫入設定檔失敗：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("寫入設定檔失敗：%w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("儲存設定檔失敗：%w", err)
	}
	cleanup = false
	return nil
}

// ClearFile removes recovery.json, returning to the fresh-install state.
func ClearFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清除設定檔失敗：%w", err)
	}
	return nil
}
