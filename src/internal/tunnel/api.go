package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	apiRetries      = 6
	retryBaseMillis = 250
	retryMaxMillis  = 8_000
)

// APIError is a structured error returned by the OpenTunnel HTTP API.
type APIError struct {
	Status  int
	Tag     string
	Message string
}

func (e *APIError) Error() string {
	tag := e.Tag
	if tag == "" {
		tag = "HttpError"
	}
	return fmt.Sprintf("%s: %s (HTTP %d)", tag, e.Message, e.Status)
}

// API is the small OpenTunnel provisioning client.
type API struct {
	base       string
	httpClient *http.Client
}

// NewAPI creates an API client against base (for example
// https://opentunnel.xyz). It relies on Go's system trust store.
func NewAPI(base string) *API {
	if strings.TrimSpace(base) == "" {
		base = defaultAPI
	}
	base = strings.TrimRight(base, "/")
	return &API{
		base: base,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (a *API) Base() string {
	return a.base
}

func (a *API) endpoint(path string) string {
	return a.base + path
}

func (a *API) tunnelPath(id, suffix string) string {
	return "/api/tunnel/" + url.PathEscape(id) + suffix
}

// ConnectURL returns the bridge WebSocket URL for a tunnel.
func (a *API) ConnectURL(id string) (string, error) {
	u, err := url.Parse(a.base)
	if err != nil {
		return "", fmt.Errorf("invalid API URL: %w", err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("invalid API URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + a.tunnelPath(id, "/connect")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type repeatMode int

const (
	repeatIdempotent repeatMode = iota
	repeatOnce
)

func retryableStatus(status int, repeat repeatMode) bool {
	if repeat == repeatOnce {
		switch status {
		case 429, 503, 521, 522, 523, 525:
			return true
		}
		return false
	}
	return status == 429 || (status >= 500 && status <= 599)
}

func cloudflareReason(status int) string {
	switch status {
	case 520:
		return "unknown error"
	case 521:
		return "server refused the connection"
	case 522:
		return "connection to the server timed out"
	case 523:
		return "server is unreachable"
	case 524:
		return "server did not answer in time"
	case 525:
		return "SSL handshake with the server failed"
	case 526:
		return "server's certificate is invalid"
	case 527:
		return "connection to the server failed"
	}
	return ""
}

func statusMessage(status int, body []byte) string {
	if reason := cloudflareReason(status); reason != "" {
		return fmt.Sprintf("Cloudflare %d: %s", status, reason)
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	runes := []rune(text)
	if len(runes) > 200 {
		text = string(runes[:200])
	}
	return text
}

func newAPIError(status int, body []byte) *APIError {
	var parsed struct {
		Tag     string `json:"_tag"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && (parsed.Tag != "" || parsed.Message != "") {
		return &APIError{Status: status, Tag: parsed.Tag, Message: parsed.Message}
	}
	return &APIError{Status: status, Tag: "HttpError", Message: statusMessage(status, body)}
}

func isDialFailure(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op == "dial" || opErr.Op == "proxyconnect"
	}
	return false
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(retryAfter), 10, 64); err == nil && seconds >= 0 {
		ms := seconds * 1000
		if ms > retryMaxMillis {
			ms = retryMaxMillis
		}
		return time.Duration(ms) * time.Millisecond
	}
	shift := attempt
	if shift > 16 {
		shift = 16
	}
	base := int64(retryBaseMillis) << uint(shift)
	if base > retryMaxMillis {
		base = retryMaxMillis
	}
	// Random delay between half and all of the capped backoff.
	min := base / 2
	if min < 1 {
		min = 1
	}
	return time.Duration(min+rand.Int63n(base-min+1)) * time.Millisecond
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *API) request(ctx context.Context, method, path, token string, body any, repeat repeatMode, out any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, a.endpoint(path), reader)
		if err != nil {
			return fmt.Errorf("building request: %w", err)
		}
		req.Header.Set("User-Agent", "opentunnel/"+OpenTunnelVersion)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := a.httpClient.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			retryable := repeat == repeatIdempotent || isDialFailure(err)
			if !retryable || attempt >= apiRetries {
				return fmt.Errorf("request failed: %w", err)
			}
			if err := sleepContext(ctx, retryDelay(attempt, "")); err != nil {
				return err
			}
			continue
		}
		responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			if attempt < apiRetries && (repeat == repeatIdempotent || isDialFailure(readErr)) {
				if err := sleepContext(ctx, retryDelay(attempt, "")); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("reading response: %w", readErr)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(bytes.TrimSpace(responseBody)) > 0 {
				if err := json.Unmarshal(responseBody, out); err != nil {
					return fmt.Errorf("decoding response: %w", err)
				}
			}
			return nil
		}
		if retryableStatus(resp.StatusCode, repeat) && attempt < apiRetries {
			if err := sleepContext(ctx, retryDelay(attempt, resp.Header.Get("Retry-After"))); err != nil {
				return err
			}
			continue
		}
		return newAPIError(resp.StatusCode, responseBody)
	}
}

func (a *API) Create(ctx context.Context) (*CreateTunnelResponse, error) {
	var out CreateTunnelResponse
	if err := a.request(ctx, http.MethodPost, "/api/tunnel", "", struct{}{}, repeatOnce, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *API) Get(ctx context.Context, token, id string) (*TunnelInfo, error) {
	var out TunnelInfo
	if err := a.request(ctx, http.MethodGet, a.tunnelPath(id, ""), token, nil, repeatIdempotent, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *API) BindCertificate(ctx context.Context, token, id, csr string) (*CertificateInfo, error) {
	var out CertificateInfo
	if err := a.request(ctx, http.MethodPost, a.tunnelPath(id, "/certificate"), token, map[string]string{"csr": csr}, repeatIdempotent, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *API) Certificate(ctx context.Context, token, id string) (*CertificateInfo, error) {
	var out CertificateInfo
	if err := a.request(ctx, http.MethodGet, a.tunnelPath(id, "/certificate"), token, nil, repeatIdempotent, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *API) Remove(ctx context.Context, token, id string) error {
	return a.request(ctx, http.MethodDelete, a.tunnelPath(id, ""), token, nil, repeatOnce, nil)
}

// IsTransient reports whether an API failure may pass on its own.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return retryableStatus(apiErr.Status, repeatIdempotent)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}
