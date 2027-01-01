package remotecontrol

import (
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// bridgeTemplate is the ego-browser Node script. The engine writes one copy per
// submission with the placeholder replaced by that session's configuration.
//
//go:embed bridge.mjs
var bridgeTemplate string

const bridgeConfigPlaceholder = "/*__CFG__*/ null"

type bridgeConfig struct {
	WS      string `json:"ws"`
	Space   string `json:"space"`
	Page    string `json:"page"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Quality int    `json:"quality"`
	MaxFPS  int    `json:"maxFps"`
}

func (s *Service) writeBridgeScript(ticket, wsURL, space, page string) (string, error) {
	if !strings.Contains(bridgeTemplate, bridgeConfigPlaceholder) {
		return "", errors.New("bridge script template is missing its configuration placeholder")
	}
	root := filepath.Join(s.opts.DataDir, "sessions")
	// Stale per-session scripts are dropped. A bridge that is already running
	// keeps its script in memory and is unaffected.
	_ = os.RemoveAll(root)
	dir := filepath.Join(root, ticket)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cfg := bridgeConfig{
		WS:      wsURL,
		Space:   space,
		Page:    page,
		Width:   MobileWidth,
		Height:  MobileHeight,
		Quality: JPEGQuality,
		MaxFPS:  MaxFPS,
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	script := strings.Replace(bridgeTemplate, bridgeConfigPlaceholder, string(raw), 1)
	path := filepath.Join(dir, "bridge.mjs")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		return "", err
	}
	return path, nil
}
