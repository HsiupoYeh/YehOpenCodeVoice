package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Event is one server-sent event from OpenCode's /api/event stream.
type Event struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Created float64         `json:"created"`
	Data    json.RawMessage `json:"data"`
}

// Events subscribes to the OpenCode event stream (GET /api/event) and calls
// onEvent for every server-sent event. onOpen, when not nil, is called once
// the stream has been established (HTTP 200); it is called again after each
// reconnect. The stream is volatile by contract (OpenCode may drop a slow
// consumer), so Events returns an error when the stream ends and callers are
// expected to reconnect.
func (c *Client) Events(ctx context.Context, types []string, onOpen func(), onEvent func(Event)) error {
	if c == nil || c.BaseURL == "" {
		return errors.New("尚未設定 OpenCode 服務位址")
	}
	endpoint := c.BaseURL + "/api/event"
	if len(types) > 0 {
		q := url.Values{}
		for _, t := range types {
			q.Add("types", t)
		}
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", c.Password)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "YehOpenCodeVoice")

	// The shared Client has an overall 15s timeout which would kill the SSE
	// stream; use a dedicated long-lived client with the same transport.
	hc := &http.Client{}
	if tr, ok := c.HTTP.Transport.(*http.Transport); ok && tr != nil {
		hc.Transport = tr.Clone()
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("連線 OpenCode 事件串流（%s）失敗：%w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := readLimited(resp.Body, 1024)
		return fmt.Errorf("OpenCode 事件串流回應 HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if onOpen != nil {
		onOpen()
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var data []byte
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) > 0 {
				var ev Event
				if err := json.Unmarshal(data, &ev); err == nil && ev.Type != "" && onEvent != nil {
					onEvent(ev)
				}
				data = data[:0]
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment / heartbeat
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			v = strings.TrimPrefix(v, " ")
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, v...)
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("讀取 OpenCode 事件串流失敗：%w", err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("OpenCode 事件串流已結束")
}

// SessionSummary is the subset of a session used for push notifications.
type SessionSummary struct {
	Title    string
	ParentID string
}

// SessionSummary fetches a session's title and parent ID (best effort, used
// to make push notifications recognisable and to ignore subagent sessions).
func (c *Client) SessionSummary(ctx context.Context, sessionID string) (SessionSummary, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.ContainsAny(sessionID, "/?#") {
		return SessionSummary{}, errors.New("無效的 session ID")
	}
	resp, err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID))
	if err != nil {
		return SessionSummary{}, err
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			Title    string  `json:"title"`
			ParentID *string `json:"parentID"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return SessionSummary{}, err
	}
	sum := SessionSummary{Title: strings.TrimSpace(out.Data.Title)}
	if out.Data.ParentID != nil {
		sum.ParentID = strings.TrimSpace(*out.Data.ParentID)
	}
	return sum, nil
}
