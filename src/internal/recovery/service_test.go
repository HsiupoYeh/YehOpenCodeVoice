package recovery

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testWebhookURL builds a syntactically valid Discord webhook URL at runtime
// so no literal credential-shaped URL is stored in the repository.
func testWebhookURL() string {
	return "https://discord.com/api/webhooks/" + strings.Repeat("1", 18) + "/" + strings.Repeat("a", 32)
}

func testSettings() Settings {
	return Settings{Enabled: true, WebhookURL: testWebhookURL()}
}

func writeTestPNG(t *testing.T, path string, width, height int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func writeAllTestAds(t *testing.T, adsDir string) {
	t.Helper()
	for _, spec := range AdSpecs {
		writeTestPNG(t, filepath.Join(adsDir, spec.Name), spec.Width, spec.Height)
	}
}

func TestValidWebhookURL(t *testing.T) {
	valid := testWebhookURL()
	got, err := ValidWebhookURL("  " + valid + "\n")
	if err != nil || got != valid {
		t.Fatalf("valid URL rejected: got=%q err=%v", got, err)
	}
	// Discord can also serve webhooks from these equivalent hosts.
	for _, host := range []string{"discordapp.com", "ptb.discord.com", "canary.discord.com"} {
		candidate := strings.Replace(valid, "discord.com", host, 1)
		if _, err := ValidWebhookURL(candidate); err != nil {
			t.Errorf("host %s rejected: %v", host, err)
		}
	}
	bad := []string{
		"",
		"   ",
		"http://discord.com/api/webhooks/123456789012345678/" + strings.Repeat("a", 32),
		"https://example.com/api/webhooks/123456789012345678/" + strings.Repeat("a", 32),
		"https://discord.com/api/webhooks/123/" + strings.Repeat("a", 32),
		"https://discord.com/api/webhooks/123456789012345678/short",
		valid + "?wait=true",
		valid + "#frag",
		strings.Replace(valid, "https://", "https://user:pass@", 1),
		strings.Replace(valid, "discord.com", "discord.com:8443", 1),
		"https://discord.com/api/v10/webhooks/123456789012345678/" + strings.Repeat("a", 32),
		"https://discord.com/api/webhooks/123456789012345678/" + strings.Repeat("a", 250),
		"https://discord.com/api/webhooks/123456789012345678/" + strings.Repeat("a", 32) + "/extra",
	}
	for _, candidate := range bad {
		if got, err := ValidWebhookURL(candidate); err == nil {
			t.Errorf("invalid URL accepted: %q (got %q)", candidate, got)
		}
	}
}

func TestSettingsStatusSaveLoadLegacy(t *testing.T) {
	cases := []struct {
		name string
		s    Settings
		want string
	}{
		{"fresh", Settings{}, "未啟用（尚未設定）"},
		{"enabled missing webhook", Settings{Enabled: true}, "未啟用（尚未設定完成：缺 Webhook）"},
		{"disabled with webhook", Settings{Enabled: false, WebhookURL: testWebhookURL()}, "未啟用（已停用）"},
		{"enabled bad webhook", Settings{Enabled: true, WebhookURL: "https://example.com/hook"}, "未啟用（Webhook URL 格式不符）"},
		{"active", testSettings(), "已啟用"},
	}
	for _, tc := range cases {
		if got := tc.s.StatusText(); got != tc.want {
			t.Errorf("%s: StatusText=%q want %q", tc.name, got, tc.want)
		}
		wantActive := tc.name == "active"
		if got := tc.s.Active(); got != wantActive {
			t.Errorf("%s: Active=%v want %v", tc.name, got, wantActive)
		}
	}

	dir := t.TempDir()
	path := SettingsPath(dir)
	if path != filepath.Join(dir, "recovery.json") {
		t.Fatalf("SettingsPath=%q", path)
	}
	s, err := LoadFile(path)
	if err != nil || s != (Settings{}) {
		t.Fatalf("missing file should be empty settings, got %+v err=%v", s, err)
	}
	if err := ClearFile(path); err != nil {
		t.Fatalf("ClearFile on missing file: %v", err)
	}

	full := testSettings()
	if err := SaveFile(path, full); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.HasPrefix(string(raw), "{") || !strings.HasSuffix(string(raw), "}\n") {
		t.Fatalf("unexpected JSON layout: %q", raw)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("stored JSON invalid: %v", err)
	}
	if len(fields) != 2 || fields["enabled"] != true || fields["webhookUrl"] != full.WebhookURL {
		t.Fatalf("stored JSON should only contain enabled and webhookUrl: %s", raw)
	}
	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if loaded != full {
		t.Fatalf("loaded=%+v want %+v", loaded, full)
	}

	// Older files may contain extra legacy fields; loading keeps only the two
	// supported fields and saving the settings again drops the legacy keys.
	legacy := `{"enabled":true,"webhookUrl":"` + full.WebhookURL + `","legacySalt":"abc","legacyHash":"def","legacyRounds":1000}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err = LoadFile(path)
	if err != nil || loaded != full {
		t.Fatalf("legacy load=%+v err=%v want %+v", loaded, err, full)
	}
	if !loaded.Active() {
		t.Fatal("legacy settings should stay active")
	}
	if err := SaveFile(path, loaded); err != nil {
		t.Fatal(err)
	}
	rewritten, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacyKey := range []string{"legacySalt", "legacyHash", "legacyRounds"} {
		if strings.Contains(string(rewritten), legacyKey) {
			t.Fatalf("legacy field %q survived save: %s", legacyKey, rewritten)
		}
	}

	if err := ClearFile(path); err != nil {
		t.Fatalf("ClearFile: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery.json still exists after ClearFile: %v", err)
	}

	// Corrupt files are reported and never yield partial settings.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(path); err == nil {
		t.Fatal("corrupt recovery.json was not rejected")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadFile(path); err != nil || s != (Settings{}) {
		t.Fatalf("empty file should load as empty settings, got %+v err=%v", s, err)
	}
}

func TestAdsFixedNamesValidationAndEndpoint(t *testing.T) {
	adsDir := filepath.Join(t.TempDir(), AdDirName)
	writeTestPNG(t, filepath.Join(adsDir, AdSpecs[0].Name), AdSpecs[0].Width, AdSpecs[0].Height)
	writeTestPNG(t, filepath.Join(adsDir, AdSpecs[2].Name), 100, 100)
	if err := os.WriteFile(filepath.Join(adsDir, AdSpecs[1].Name), []byte("not a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestPNG(t, filepath.Join(adsDir, "other.png"), 16, 16)

	info := InspectAd(adsDir, AdSpecs[0].Name)
	if !info.Exists || !info.Valid || info.Width != 320 || info.Height != 180 {
		t.Fatalf("first ad info=%+v", info)
	}
	info = InspectAd(adsDir, AdSpecs[1].Name)
	if !info.Exists || info.Valid {
		t.Fatalf("corrupt ad info=%+v", info)
	}
	info = InspectAd(adsDir, AdSpecs[2].Name)
	if !info.Valid || info.Width != 100 || info.Height != 100 {
		t.Fatalf("replaced ad should report actual size: %+v", info)
	}
	info = InspectAd(adsDir, AdSpecs[3].Name)
	if info.Exists || info.Valid {
		t.Fatalf("missing ad info=%+v", info)
	}
	if info := InspectAd(adsDir, "other.png"); info.Spec.Name != "" || info.Valid {
		t.Fatalf("non-fixed filename accepted: %+v", info)
	}
	gotAds := AvailableAds(adsDir)
	if len(gotAds) != 2 || gotAds[0] != AdSpecs[0].Name || gotAds[1] != AdSpecs[2].Name {
		t.Fatalf("AvailableAds=%v", gotAds)
	}
	if _, ok := ReadAd(adsDir, "other.png"); ok {
		t.Fatal("ReadAd accepted a non-fixed filename")
	}
	if _, ok := ReadAd(adsDir, "../other.png"); ok {
		t.Fatal("ReadAd accepted a traversal filename")
	}

	root := t.TempDir()
	path := filepath.Join(root, "config", FileName)
	if err := SaveFile(path, testSettings()); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Path: path, AdsDir: adsDir, HTTPClient: (&discordCapture{}).client()})
	h := svc.Handler()

	req := httptest.NewRequest(http.MethodGet, "/__recovery/ad/"+AdSpecs[0].Name, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad endpoint status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("ad Content-Type=%q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("ad Cache-Control=%q", cc)
	}
	wantData, _ := os.ReadFile(filepath.Join(adsDir, AdSpecs[0].Name))
	if !bytes.Equal(rec.Body.Bytes(), wantData) {
		t.Fatal("ad endpoint bytes differ from file")
	}

	for _, bad := range []string{
		"/__recovery/ad/" + AdSpecs[1].Name,
		"/__recovery/ad/" + AdSpecs[3].Name,
		"/__recovery/ad/other.png",
		"/__recovery/ad/..%2Fconfig%2Frecovery.json",
		"/__recovery/ad/",
	} {
		req := httptest.NewRequest(http.MethodGet, bad, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status=%d want 404 body=%s", bad, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), testWebhookURL()) {
			t.Errorf("GET %s leaked config", bad)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/__recovery/ad/"+AdSpecs[0].Name, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST ad status=%d want 405", rec.Code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type discordCapture struct {
	mu       sync.Mutex
	urls     []string
	payloads []discordPayload
	raw      [][]byte
	attempts int
	err      error
	status   int
}

func (d *discordCapture) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		d.mu.Lock()
		d.attempts++
		err := d.err
		status := d.status
		d.mu.Unlock()
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		var p discordPayload
		_ = json.Unmarshal(body, &p)
		d.mu.Lock()
		d.urls = append(d.urls, req.URL.String())
		d.payloads = append(d.payloads, p)
		d.raw = append(d.raw, body)
		d.mu.Unlock()
		if status == 0 {
			status = http.StatusNoContent
		}
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})}
}

func (d *discordCapture) setErr(err error) {
	d.mu.Lock()
	d.err = err
	d.mu.Unlock()
}

func (d *discordCapture) setStatus(status int) {
	d.mu.Lock()
	d.status = status
	d.mu.Unlock()
}

func (d *discordCapture) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.payloads)
}

func (d *discordCapture) attemptCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.attempts
}

func (d *discordCapture) last() (discordPayload, string, []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := len(d.payloads) - 1
	if n < 0 {
		return discordPayload{}, "", nil
	}
	return d.payloads[n], d.urls[n], append([]byte(nil), d.raw[n]...)
}

type testClock struct{ t time.Time }

func (c *testClock) Now() time.Time { return c.t }
func (c *testClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

type testEnv struct {
	t         *testing.T
	root      string
	path      string
	adsDir    string
	capture   *discordCapture
	clock     *testClock
	logs      []string
	pairCalls int
	pairErr   error
	pairURL   string
	pairTTL   int
	paired    bool
	svc       *Service
	h         http.Handler
}

func newTestEnv(t *testing.T, withSettings, withAds bool) *testEnv {
	t.Helper()
	root := t.TempDir()
	env := &testEnv{
		t:       t,
		root:    root,
		path:    filepath.Join(root, "config", FileName),
		adsDir:  AdDir(root),
		capture: &discordCapture{},
		clock:   &testClock{t: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)},
		pairURL: "https://public.example/auth/connect/onetimecode",
		pairTTL: 299,
	}
	if withAds {
		writeAllTestAds(t, env.adsDir)
	}
	if withSettings {
		if err := SaveFile(env.path, testSettings()); err != nil {
			t.Fatal(err)
		}
	}
	env.svc = New(Options{
		Path:       env.path,
		AdsDir:     env.adsDir,
		HTTPClient: env.capture.client(),
		Now:        env.clock.Now,
		Logf: func(format string, args ...any) {
			env.logs = append(env.logs, fmt.Sprintf(format, args...))
		},
		Session: func(*http.Request) bool { return env.paired },
		Pair: func(ctx context.Context) (string, int, error) {
			env.pairCalls++
			if env.pairErr != nil {
				return "", 0, env.pairErr
			}
			return env.pairURL, env.pairTTL, nil
		},
	})
	env.h = env.svc.Handler()
	return env
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, remote string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	if remote != "" {
		req.RemoteAddr = remote
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s %s Cache-Control=%q want no-store", method, path, got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("%s %s X-Content-Type-Options=%q", method, path, got)
	}
	bodyText := rec.Body.String()
	if strings.Contains(bodyText, "認證碼") {
		t.Fatalf("%s %s body still uses old wording: %s", method, path, bodyText)
	}
	return rec
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var er errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	if strings.TrimSpace(er.Error) == "" {
		t.Fatalf("empty error message in %q", rec.Body.String())
	}
	return er.Error
}

var sixDigits = regexp.MustCompile(`\d{6}`)

func codeFromPayload(t *testing.T, p discordPayload) string {
	t.Helper()
	code := sixDigits.FindString(p.Content)
	if len(code) != 6 {
		t.Fatalf("no 6-digit code in Discord message %q", p.Content)
	}
	want := "YehOpenCodeVoice 配對驗證碼：" + code + "（5 分鐘內有效，請勿提供他人）"
	if p.Content != want {
		t.Fatalf("Discord message=%q want %q", p.Content, want)
	}
	if len(p.AllowedMentions.Parse) != 0 {
		t.Fatalf("allowed_mentions.parse=%v want empty", p.AllowedMentions.Parse)
	}
	return code
}

func wrongCode(code string) string {
	n, _ := strconv.Atoi(code)
	return fmt.Sprintf("%06d", (n+1)%1_000_000)
}

func (e *testEnv) challenge() challengeResponse {
	e.t.Helper()
	rec := doJSON(e.t, e.h, http.MethodGet, "/__recovery/challenge", nil, "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("challenge status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ch challengeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ch); err != nil {
		e.t.Fatal(err)
	}
	if ch.ChallengeID == "" || ch.Target < targetMin || ch.Target > targetMax || ch.Scale != SliderScale || ch.ExpiresIn != int(SliderTTL/time.Second) {
		e.t.Fatalf("challenge=%+v", ch)
	}
	return ch
}

func (e *testEnv) slider(id string, position int, remote string) (int, sliderResponse) {
	e.t.Helper()
	rec := doJSON(e.t, e.h, http.MethodPost, "/__recovery/slider", sliderRequest{ChallengeID: id, Position: position}, remote)
	var sr sliderResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
			e.t.Fatal(err)
		}
	}
	return rec.Code, sr
}

func (e *testEnv) earnToken(remote string) string {
	e.t.Helper()
	ch := e.challenge()
	code, sr := e.slider(ch.ChallengeID, ch.Target, remote)
	if code != http.StatusOK || !sr.Passed || sr.Token == "" || sr.TokenExpiresIn != int(SendTokenTTL/time.Second) {
		e.t.Fatalf("earnToken status=%d response=%+v", code, sr)
	}
	return sr.Token
}

func (e *testEnv) send(token, remote string) *httptest.ResponseRecorder {
	e.t.Helper()
	return doJSON(e.t, e.h, http.MethodPost, "/__recovery/send", sendRequest{Token: token}, remote)
}

func (e *testEnv) verify(id, code, remote string) *httptest.ResponseRecorder {
	e.t.Helper()
	return doJSON(e.t, e.h, http.MethodPost, "/__recovery/verify", verifyRequest{ChallengeID: id, Code: code}, remote)
}

func TestServiceSliderSendVerifyAndPrivacy(t *testing.T) {
	env := newTestEnv(t, true, true)
	h := env.h

	// Status never reveals configuration details.
	rec := doJSON(t, h, http.MethodGet, "/__recovery/status", nil, "")
	var st statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Paired {
		t.Fatalf("status=%+v want enabled unpaired", st)
	}
	env.paired = true
	rec = doJSON(t, h, http.MethodGet, "/__recovery/status", nil, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || !st.Paired {
		t.Fatalf("status=%+v want enabled paired", st)
	}
	env.paired = false
	if strings.Contains(rec.Body.String(), testWebhookURL()) {
		t.Fatal("status leaked configuration")
	}

	// Challenge lists only the existing fixed ads and a random target.
	first := env.challenge()
	if len(first.Ads) != len(AdSpecs) {
		t.Fatalf("challenge ads=%+v want %d entries", first.Ads, len(AdSpecs))
	}
	for i, spec := range AdSpecs {
		a := first.Ads[i]
		if a.Name != spec.Name || a.URL != "/__recovery/ad/"+spec.Name || a.Width != spec.Width || a.Height != spec.Height || a.DPR != spec.DPR {
			t.Fatalf("ad entry %d = %+v want spec %+v", i, a, spec)
		}
	}
	second := env.challenge()
	if second.Target == first.Target || absInt(second.Target-first.Target) < 80 {
		t.Fatalf("consecutive challenge targets too close: %d then %d", first.Target, second.Target)
	}

	// A missed drag fails, rerolls the target on the same challenge, and the
	// old target no longer passes.
	wrongPos := first.Target + 300
	if wrongPos > SliderScale {
		wrongPos = first.Target - 300
	}
	code, sr := env.slider(first.ChallengeID, wrongPos, "198.51.100.10:1234")
	if code != http.StatusOK || sr.Passed || sr.Target == 0 || sr.Target == first.Target || sr.Token != "" {
		t.Fatalf("wrong slider status=%d response=%+v", code, sr)
	}
	rerolled := sr.Target
	code, sr = env.slider(first.ChallengeID, first.Target, "198.51.100.10:1234")
	if code != http.StatusOK || sr.Passed {
		t.Fatalf("old target should fail after reroll: status=%d response=%+v", code, sr)
	}
	rerolled = sr.Target
	code, sr = env.slider(first.ChallengeID, rerolled, "198.51.100.10:1234")
	if code != http.StatusOK || !sr.Passed || sr.Token == "" || sr.TokenExpiresIn != int(SendTokenTTL/time.Second) {
		t.Fatalf("correct slider status=%d response=%+v", code, sr)
	}
	token := sr.Token
	if env.capture.attemptCount() != 0 {
		t.Fatalf("Discord contacted before send button: %d", env.capture.attemptCount())
	}
	// The slider challenge is single-use.
	if code, _ := env.slider(first.ChallengeID, rerolled, "198.51.100.10:1234"); code != http.StatusGone {
		t.Fatalf("replayed slider status=%d want 410", code)
	}

	// Send rejects missing/unknown tokens without contacting Discord.
	if rec := env.send("", "198.51.100.10:1234"); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.send("unknown-token", "198.51.100.10:1234"); rec.Code != http.StatusGone {
		t.Fatalf("unknown token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, env.send("unknown-token", "198.51.100.10:1234")); !strings.Contains(msg, "驗證") {
		t.Fatalf("unknown token message=%q", msg)
	}

	// Valid token sends the fixed-format code once and returns a random code
	// challenge id, never the webhook or token.
	rec = env.send(token, "198.51.100.10:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sent sendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.ChallengeID == "" || sent.ExpiresIn != 300 || sent.ResendAfter != 60 {
		t.Fatalf("send response=%+v", sent)
	}
	if env.capture.count() != 1 {
		t.Fatalf("Discord calls=%d want 1", env.capture.count())
	}
	payload, url, rawBody := env.capture.last()
	if url != testWebhookURL() {
		t.Fatal("Discord URL mismatch")
	}
	if !strings.Contains(string(rawBody), `"allowed_mentions":{"parse":[]}`) {
		t.Fatalf("payload missing empty allowed_mentions: %s", rawBody)
	}
	verifyCode := codeFromPayload(t, payload)
	if strings.Contains(rec.Body.String(), testWebhookURL()) || strings.Contains(rec.Body.String(), token) {
		t.Fatal("send response leaked configuration or token")
	}
	// The send token is single-use even if the code is never verified.
	if rec := env.send(token, "198.51.100.10:1234"); rec.Code != http.StatusGone {
		t.Fatalf("send token replay status=%d body=%s", rec.Code, rec.Body.String())
	}
	if env.capture.count() != 1 {
		t.Fatalf("Discord called again on token replay: %d", env.capture.count())
	}

	// Wrong code decrements remaining attempts; correct code returns the
	// pairing link minted only after verification and is single-use.
	rec = env.verify(sent.ChallengeID, wrongCode(verifyCode), "198.51.100.10:1234")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); msg != "驗證碼不正確（還可嘗試 4 次）" {
		t.Fatalf("wrong code message=%q", msg)
	}
	if env.pairCalls != 0 {
		t.Fatalf("Pair called %d times before correct code", env.pairCalls)
	}
	rec = env.verify(sent.ChallengeID, verifyCode, "198.51.100.10:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	var verified verifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &verified); err != nil {
		t.Fatal(err)
	}
	if verified.URL != env.pairURL || verified.ExpiresIn != 299 {
		t.Fatalf("verify response=%+v", verified)
	}
	if !strings.HasPrefix(verified.QR, "data:image/png;base64,") {
		t.Fatalf("verify response missing inline QR PNG data URL: %.60q", verified.QR)
	}
	qrPNG, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(verified.QR, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode QR base64: %v", err)
	}
	if cfg, err := png.DecodeConfig(bytes.NewReader(qrPNG)); err != nil || cfg.Width != 1024 || cfg.Height != 1024 {
		t.Fatalf("QR PNG invalid: cfg=%+v err=%v", cfg, err)
	}
	if env.pairCalls != 1 {
		t.Fatalf("Pair calls=%d want 1", env.pairCalls)
	}
	rec = env.verify(sent.ChallengeID, verifyCode, "198.51.100.10:1234")
	if rec.Code != http.StatusGone {
		t.Fatalf("replay status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "已失效") || !strings.Contains(msg, "驗證碼") {
		t.Fatalf("replay message=%q", msg)
	}
	if env.pairCalls != 1 {
		t.Fatalf("Pair called again after replay: %d", env.pairCalls)
	}

	// The host-wide cooldown rejects a new send during 60 seconds and reports
	// the remaining wait; the token is kept so the same pass can retry later.
	retryToken := env.earnToken("203.0.113.99:5555")
	rec = env.send(retryToken, "203.0.113.99:5555")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("cooldown status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); msg != "請等待 60 秒後再重新發送驗證碼" {
		t.Fatalf("cooldown message=%q", msg)
	}
	env.clock.Advance(25 * time.Second)
	rec = env.send(retryToken, "203.0.113.99:5555")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("cooldown +25s status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); msg != "請等待 35 秒後再重新發送驗證碼" {
		t.Fatalf("cooldown +25s message=%q", msg)
	}
	if env.capture.count() != 1 {
		t.Fatalf("Discord called during cooldown: %d", env.capture.count())
	}
	env.clock.Advance(35 * time.Second)
	rec = env.send(retryToken, "203.0.113.99:5555")
	if rec.Code != http.StatusOK {
		t.Fatalf("send after cooldown status=%d body=%s", rec.Code, rec.Body.String())
	}
	if env.capture.count() != 2 {
		t.Fatalf("Discord calls=%d want 2", env.capture.count())
	}
	if joined := strings.Join(env.logs, "\n"); strings.Contains(joined, "203.0.113.9") || strings.Contains(joined, testWebhookURL()) {
		t.Fatalf("transport failure log leaked details: %s", joined)
	}

	// Logs must not contain credentials, webhook URLs, codes or pairing links.
	joined := strings.Join(env.logs, "\n")
	for _, secret := range []string{testWebhookURL(), "aaaa", verifyCode, env.pairURL, "onetimecode"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("log leaked secret %q: %s", secret, joined)
		}
	}
	for _, body := range []string{rec.Body.String(), doJSON(t, h, http.MethodGet, "/__recovery/status", nil, "").Body.String()} {
		if strings.Contains(body, testWebhookURL()) {
			t.Fatalf("response leaked configuration: %s", body)
		}
	}
}

func TestServiceChallengeListsOnlyExistingAds(t *testing.T) {
	env := newTestEnv(t, true, false)
	if err := os.MkdirAll(env.adsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestPNG(t, filepath.Join(env.adsDir, AdSpecs[1].Name), AdSpecs[1].Width, AdSpecs[1].Height)
	writeTestPNG(t, filepath.Join(env.adsDir, AdSpecs[3].Name), AdSpecs[3].Width, AdSpecs[3].Height)
	if err := os.WriteFile(filepath.Join(env.adsDir, AdSpecs[2].Name), []byte("\x89PNG\r\n\x1a\nbroken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch := env.challenge()
	if len(ch.Ads) != 2 || ch.Ads[0].Name != AdSpecs[1].Name || ch.Ads[1].Name != AdSpecs[3].Name {
		t.Fatalf("challenge ads=%+v", ch.Ads)
	}
}

func TestServiceDisabledAndInvalidRequests(t *testing.T) {
	env := newTestEnv(t, false, true)
	h := env.h

	rec := doJSON(t, h, http.MethodGet, "/__recovery/status", nil, "")
	var st statusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Enabled || st.Paired {
		t.Fatalf("missing file status=%+v", st)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/__recovery/challenge", nil},
		{http.MethodPost, "/__recovery/slider", sliderRequest{ChallengeID: "id", Position: 500}},
		{http.MethodPost, "/__recovery/send", sendRequest{Token: "tok"}},
		{http.MethodPost, "/__recovery/verify", verifyRequest{ChallengeID: "id", Code: "123456"}},
	} {
		rec := doJSON(t, h, tc.method, tc.path, tc.body, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("disabled %s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if msg := decodeError(t, rec); !strings.Contains(msg, "尚未啟用") {
			t.Fatalf("disabled message=%q", msg)
		}
	}

	if err := SaveFile(env.path, testSettings()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		body         any
		want         int
	}{
		{http.MethodPost, "/__recovery/status", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/__recovery/challenge", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/__recovery/slider", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/__recovery/send", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/__recovery/verify", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/__recovery/nope", nil, http.StatusNotFound},
		{http.MethodPost, "/__recovery/slider", sliderRequest{}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/slider", sliderRequest{ChallengeID: "x", Position: -1}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/slider", sliderRequest{ChallengeID: "x", Position: SliderScale + 1}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/slider", sliderRequest{ChallengeID: "x", Position: 500}, http.StatusGone},
		{http.MethodPost, "/__recovery/send", sendRequest{Token: "   "}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/verify", verifyRequest{}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/verify", verifyRequest{ChallengeID: "x", Code: "12345"}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/verify", verifyRequest{ChallengeID: "x", Code: "12345a"}, http.StatusBadRequest},
		{http.MethodPost, "/__recovery/verify", verifyRequest{ChallengeID: "x", Code: "123456"}, http.StatusGone},
	} {
		rec := doJSON(t, h, tc.method, tc.path, tc.body, "")
		if rec.Code != tc.want {
			t.Errorf("%s %s status=%d want %d body=%s", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
		_ = decodeError(t, rec)
	}
	// Malformed JSON, and a legacy request body with only the removed field.
	for _, path := range []string{"/__recovery/slider", "/__recovery/send", "/__recovery/verify"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{bad"))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed JSON %s status=%d", path, rec.Code)
		}
	}
	rec = doJSON(t, h, http.MethodPost, "/__recovery/send", map[string]string{"password": "legacy"}, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("legacy send body status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "滑桿") {
		t.Fatalf("legacy send body message=%q", msg)
	}
}

func TestServiceGlobalCooldownAcrossIPsAndFailureCounts(t *testing.T) {
	env := newTestEnv(t, true, true)
	remoteA := "198.51.100.30:1000"
	remoteB := "198.51.100.31:2000"
	remoteC := "198.51.100.32:3000"

	token := env.earnToken(remoteA)
	if rec := env.send(token, remoteA); rec.Code != http.StatusOK {
		t.Fatalf("first send status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Different IP is still inside the same host-wide cooldown.
	env.clock.Advance(61 * time.Second)
	token = env.earnToken(remoteB)
	env.capture.setErr(errors.New("dial tcp 203.0.113.9:443: timeout"))
	rec := env.send(token, remoteB)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("discord failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	msg := decodeError(t, rec)
	if !strings.Contains(msg, "無法發送驗證碼到 Discord") {
		t.Fatalf("discord failure message=%q", msg)
	}
	if msg != "無法發送驗證碼到 Discord，請確認 Webhook 設定後再試" {
		t.Fatalf("discord failure message=%q", msg)
	}
	// The failed attempt consumed its token and still counts toward cooldown.
	if rec := env.send(token, remoteB); rec.Code != http.StatusGone {
		t.Fatalf("failed send token should be consumed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(30 * time.Second)
	token = env.earnToken(remoteC)
	rec = env.send(token, remoteC)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("cooldown after failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); msg != "請等待 30 秒後再重新發送驗證碼" {
		t.Fatalf("cooldown after failure message=%q", msg)
	}
	env.capture.setErr(nil)
	env.clock.Advance(30 * time.Second)
	if rec := env.send(token, remoteC); rec.Code != http.StatusOK {
		t.Fatalf("send after failed-attempt cooldown status=%d body=%s", rec.Code, rec.Body.String())
	}

	// No per-IP or hourly caps remain: 31 sends in ~30 minutes from one IP all
	// pass as long as each is 60 seconds after the previous attempt.
	for i := 0; i < 31; i++ {
		env.clock.Advance(60 * time.Second)
		tok := env.earnToken(remoteA)
		rec := env.send(tok, remoteA)
		if rec.Code != http.StatusOK {
			t.Fatalf("send #%d after cooldown status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if env.capture.count() != 33 {
		t.Fatalf("Discord successful sends=%d want 33", env.capture.count())
	}
}

func TestServiceSliderTokenAndCodeExpiry(t *testing.T) {
	env := newTestEnv(t, true, true)
	remote := "203.0.113.5:4000"

	// Slider challenge expires after SliderTTL.
	ch := env.challenge()
	env.clock.Advance(SliderTTL + time.Second)
	code, _ := env.slider(ch.ChallengeID, ch.Target, remote)
	if code != http.StatusGone {
		t.Fatalf("expired slider status=%d want 410", code)
	}

	// Passing the slider yields a 2-minute single-use send token.
	ch = env.challenge()
	code, sr := env.slider(ch.ChallengeID, ch.Target, remote)
	if code != http.StatusOK || !sr.Passed {
		t.Fatalf("slider pass status=%d response=%+v", code, sr)
	}
	env.clock.Advance(SendTokenTTL + time.Second)
	rec := env.send(sr.Token, remote)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired send token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "逾時") || !strings.Contains(msg, "滑桿") {
		t.Fatalf("expired send token message=%q", msg)
	}
	if env.capture.attemptCount() != 0 {
		t.Fatal("expired token contacted Discord")
	}

	// Four wrong codes are tolerated with decreasing counts; the fifth
	// consumes the code immediately.
	token := env.earnToken(remote)
	rec = env.send(token, remote)
	if rec.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sent sendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	payload, _, _ := env.capture.last()
	verifyCode := codeFromPayload(t, payload)
	bad := wrongCode(verifyCode)
	for i, wantLeft := range []int{4, 3, 2, 1} {
		rec = env.verify(sent.ChallengeID, bad, remote)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong attempt %d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
		if msg := decodeError(t, rec); msg != fmt.Sprintf("驗證碼不正確（還可嘗試 %d 次）", wantLeft) {
			t.Fatalf("wrong attempt %d message=%q", i+1, msg)
		}
	}
	rec = env.verify(sent.ChallengeID, bad, remote)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("5th wrong attempt status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "錯誤次數過多") || !strings.Contains(msg, "驗證碼") {
		t.Fatalf("5th wrong attempt message=%q", msg)
	}
	rec = env.verify(sent.ChallengeID, verifyCode, remote)
	if rec.Code != http.StatusGone {
		t.Fatalf("correct code after 5 wrong attempts status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Sending a new code after cooldown invalidates the previous challenge.
	env.clock.Advance(61 * time.Second)
	token = env.earnToken(remote)
	rec = env.send(token, remote)
	if rec.Code != http.StatusOK {
		t.Fatalf("send #2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var second sendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	payload, _, _ = env.capture.last()
	secondCode := codeFromPayload(t, payload)
	if rec := env.verify(sent.ChallengeID, secondCode, remote); rec.Code != http.StatusGone {
		t.Fatalf("old code challenge should be invalidated: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Expired code reports a distinct, explicit expiry message.
	env.clock.Advance(CodeTTL + time.Second)
	rec = env.verify(second.ChallengeID, secondCode, remote)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "已過期") || !strings.Contains(msg, "驗證碼") {
		t.Fatalf("expired code message=%q", msg)
	}
}

func TestServicePairFailureAndMissingPairCallback(t *testing.T) {
	env := newTestEnv(t, true, true)
	remote := "198.51.100.40:1234"

	token := env.earnToken(remote)
	rec := env.send(token, remote)
	if rec.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sent sendResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sent)
	payload, _, _ := env.capture.last()
	verifyCode := codeFromPayload(t, payload)

	// Pairing failure happens only after the code is verified; it consumes
	// the code challenge and returns a clear message without leaking details.
	env.pairErr = errors.New("OpenCode 暫時無法連線")
	rec = env.verify(sent.ChallengeID, verifyCode, remote)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("pair failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	msg := decodeError(t, rec)
	if !strings.Contains(msg, "無法向 OpenCode 取得配對連結") || !strings.Contains(msg, "重新發送驗證碼") {
		t.Fatalf("pair failure message=%q", msg)
	}
	if env.pairCalls != 1 {
		t.Fatalf("pair calls=%d want 1", env.pairCalls)
	}
	if rec := env.verify(sent.ChallengeID, verifyCode, remote); rec.Code != http.StatusGone {
		t.Fatalf("challenge should be consumed after pair failure, status=%d", rec.Code)
	}

	// A missing pair callback is reported with the same clear wording.
	env.svc.opts.Pair = nil
	env.clock.Advance(61 * time.Second)
	token = env.earnToken(remote)
	rec = env.send(token, remote)
	if rec.Code != http.StatusOK {
		t.Fatalf("send #2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sent)
	payload, _, _ = env.capture.last()
	verifyCode = codeFromPayload(t, payload)
	rec = env.verify(sent.ChallengeID, verifyCode, remote)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing pair callback status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "重新發送驗證碼") {
		t.Fatalf("missing pair callback message=%q", msg)
	}
}

func TestServiceDiscordHTTPFailureIsSafeAndCountsCooldown(t *testing.T) {
	env := newTestEnv(t, true, true)
	remote := "198.51.100.41:1234"

	env.capture.setStatus(http.StatusInternalServerError)
	token := env.earnToken(remote)
	rec := env.send(token, remote)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("discord HTTP 500 status=%d body=%s", rec.Code, rec.Body.String())
	}
	msg := decodeError(t, rec)
	if !strings.Contains(msg, "無法發送驗證碼到 Discord") {
		t.Fatalf("discord HTTP 500 message=%q", msg)
	}
	for _, leak := range []string{testWebhookURL(), "aaaa"} {
		joined := msg + "\n" + strings.Join(env.logs, "\n")
		if strings.Contains(joined, leak) {
			t.Fatalf("discord failure leaked %q: %s", leak, joined)
		}
	}
	// Cooldown starts at the failed attempt.
	token = env.earnToken(remote)
	rec = env.send(token, remote)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("cooldown after HTTP failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec); msg != "請等待 60 秒後再重新發送驗證碼" {
		t.Fatalf("cooldown message=%q", msg)
	}
	// After the cooldown, a successful send works normally.
	env.capture.setStatus(http.StatusNoContent)
	env.clock.Advance(61 * time.Second)
	token = env.earnToken(remote)
	if rec := env.send(token, remote); rec.Code != http.StatusOK {
		t.Fatalf("send after cooldown status=%d body=%s", rec.Code, rec.Body.String())
	}
}
