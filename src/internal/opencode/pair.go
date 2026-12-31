package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Pairing is a one-time OpenCode pairing code.
type Pairing struct {
	Code      string    `json:"code"`
	ExpiresIn int       `json:"expires_in"`
	CreatedAt time.Time `json:"-"`
}

// ExpiresAt returns when the in-memory code stops working.
func (p Pairing) ExpiresAt() time.Time {
	seconds := p.ExpiresIn
	if seconds <= 0 {
		seconds = 300
	}
	return p.CreatedAt.Add(time.Duration(seconds) * time.Second)
}

// CreatePairing calls POST /api/pair. The code is single-use and short-lived
// (normally 5 minutes); it is redeemed through GET /auth/connect/:code.
func (c *Client) CreatePairing(ctx context.Context) (Pairing, error) {
	resp, err := c.do(ctx, http.MethodPost, "/api/pair")
	if err != nil {
		return Pairing{}, err
	}
	defer resp.Body.Close()
	var p Pairing
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		return Pairing{}, fmt.Errorf("解析 OpenCode 配對回應失敗：%w", err)
	}
	if strings.TrimSpace(p.Code) == "" {
		return Pairing{}, fmt.Errorf("OpenCode 未回傳配對碼")
	}
	p.CreatedAt = time.Now()
	return p, nil
}

// PublicPairURL builds the one-time pairing link on the public tunnel origin.
// The tunnel forwards /auth/connect/:code unchanged to the same OpenCode
// server we called /api/pair on, so OpenCode redeems its own code and issues
// its own session cookie for this public host.
func PublicPairURL(publicBase string, code string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(publicBase), "/")
	if base == "" {
		return "", fmt.Errorf("尚未取得公開網址")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("公開網址無效：%q", publicBase)
	}
	return base + "/auth/connect/" + url.PathEscape(strings.TrimSpace(code)), nil
}

// FormatExpiry renders a short remaining-time string for the GUI.
func FormatExpiry(remaining time.Duration) string {
	if remaining <= 0 {
		return "已過期"
	}
	sec := int(remaining.Round(time.Second) / time.Second)
	if sec < 0 {
		sec = 0
	}
	return strconv.Itoa(sec/60) + " 分 " + strconv.Itoa(sec%60) + " 秒"
}
