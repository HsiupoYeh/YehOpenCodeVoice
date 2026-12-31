// Package webpush implements Web Push message encryption (RFC 8291 /
// aes128gcm per RFC 8188) and VAPID (RFC 8292) using only the Go standard
// library. It is used by the local gateway to deliver completion
// notifications to the YehOpenCodeVoice PWA on the user's phone.
package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// RecordSize is the aes128gcm record size we announce (RFC 8291 sets a
	// single record and recommends 4096, the minimum push services support).
	RecordSize = 4096
	// MaxPlaintext is the largest plaintext that fits in one record with the
	// padding delimiter and the AES-GCM authentication tag.
	MaxPlaintext = RecordSize - 1 - 16
)

var b64 = base64.RawURLEncoding

// Keys is the browser-provided encryption material of a push subscription.
type Keys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Subscription mirrors the JSON produced by PushSubscription.toJSON().
type Subscription struct {
	Endpoint       string   `json:"endpoint"`
	Keys           Keys     `json:"keys"`
	ExpirationTime *float64 `json:"expirationTime,omitempty"`
}

// ValidateSubscription checks that a browser subscription is usable before it
// is stored or used (https endpoint, valid P-256 public key, 16-byte auth).
func ValidateSubscription(sub Subscription) error {
	endpoint := strings.TrimSpace(sub.Endpoint)
	if endpoint == "" || len(endpoint) > 4096 {
		return errors.New("缺少或過長的 push endpoint")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return errors.New("push endpoint 格式無效")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("push endpoint 必須是 HTTPS")
	}
	uaBytes, err := b64.DecodeString(strings.TrimSpace(sub.Keys.P256DH))
	if err != nil || len(uaBytes) != 65 || uaBytes[0] != 0x04 {
		return errors.New("p256dh 公鑰格式無效")
	}
	if _, err := ecdh.P256().NewPublicKey(uaBytes); err != nil {
		return errors.New("p256dh 不是有效的 P-256 公鑰")
	}
	auth, err := b64.DecodeString(strings.TrimSpace(sub.Keys.Auth))
	if err != nil || len(auth) != 16 {
		return errors.New("auth 密鑰格式無效")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// VAPID holds an application server key pair and the contact subject used in
// the VAPID JWT. The public key is the base64url (unpadded) uncompressed
// P-256 point that browsers receive as applicationServerKey.
type VAPID struct {
	PrivateKey *ecdsa.PrivateKey
	PublicKey  string
	Subject    string
}

// DefaultVAPIDSubject is the VAPID "sub" claim. Push services only validate
// that it is a mailto: or https: URL; no mail is ever sent.
const DefaultVAPIDSubject = "mailto:yeh-open-code-voice@users.noreply.github.com"

// GenerateVAPID creates a fresh P-256 application server key pair.
func GenerateVAPID(subject string) (*VAPID, error) {
	if strings.TrimSpace(subject) == "" {
		subject = DefaultVAPIDSubject
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("webpush: 產生 VAPID 金鑰失敗：%w", err)
	}
	return vapidFromKey(key, subject)
}

// LoadVAPID rebuilds a VAPID key from a raw 32-byte private scalar.
func LoadVAPID(privateRaw []byte, subject string) (*VAPID, error) {
	if len(privateRaw) != 32 {
		return nil, errors.New("webpush: VAPID 私鑰長度必須是 32 bytes")
	}
	if strings.TrimSpace(subject) == "" {
		subject = DefaultVAPIDSubject
	}
	curve := elliptic.P256()
	x, y := curve.ScalarBaseMult(privateRaw)
	key := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y},
		D:         new(big.Int).SetBytes(privateRaw),
	}
	return vapidFromKey(key, subject)
}

func vapidFromKey(key *ecdsa.PrivateKey, subject string) (*VAPID, error) {
	pub, err := key.PublicKey.ECDH()
	if err != nil {
		return nil, fmt.Errorf("webpush: 無法匯出 VAPID 公鑰：%w", err)
	}
	return &VAPID{
		PrivateKey: key,
		PublicKey:  b64.EncodeToString(pub.Bytes()),
		Subject:    subject,
	}, nil
}

// PrivateKeyRaw returns the 32-byte big-endian private scalar for persistence.
func (v *VAPID) PrivateKeyRaw() []byte {
	return v.PrivateKey.D.FillBytes(make([]byte, 32))
}

// JWT builds the VAPID authorization token for one push endpoint at time now.
func (v *VAPID) JWT(endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("webpush: 無效的 push endpoint")
	}
	aud := u.Scheme + "://" + u.Host
	subject := v.Subject
	if strings.TrimSpace(subject) == "" {
		subject = DefaultVAPIDSubject
	}
	header := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{
		Aud: aud,
		Exp: now.Add(12 * time.Hour).Unix(),
		Sub: subject,
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, v.PrivateKey, digest[:])
	if err != nil {
		return "", fmt.Errorf("webpush: VAPID 簽章失敗：%w", err)
	}
	// JWS ES256 uses the raw 64-byte R||S form, not ASN.1 DER.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + b64.EncodeToString(sig), nil
}

// Encrypt produces an aes128gcm request body (RFC 8188 header + RFC 8291
// ciphertext) for a single push message.
func Encrypt(payload []byte, p256dh, authSecret string) ([]byte, error) {
	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("webpush: 產生臨時金鑰失敗：%w", err)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("webpush: 產生 salt 失敗：%w", err)
	}
	return encryptWith(payload, p256dh, authSecret, asPriv, salt)
}

func encryptWith(payload []byte, p256dh, authSecret string, asPriv *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(salt) != 16 {
		return nil, errors.New("webpush: salt 長度必須是 16 bytes")
	}
	uaBytes, err := b64.DecodeString(strings.TrimSpace(p256dh))
	if err != nil || len(uaBytes) != 65 || uaBytes[0] != 0x04 {
		return nil, errors.New("webpush: p256dh 公鑰格式錯誤")
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaBytes)
	if err != nil {
		return nil, fmt.Errorf("webpush: p256dh 公鑰無效：%w", err)
	}
	auth, err := b64.DecodeString(strings.TrimSpace(authSecret))
	if err != nil || len(auth) != 16 {
		return nil, errors.New("webpush: auth 密鑰格式錯誤")
	}
	if len(payload) > MaxPlaintext {
		return nil, fmt.Errorf("webpush: 通知內容過大（%d bytes，上限 %d）", len(payload), MaxPlaintext)
	}
	asPub := asPriv.PublicKey().Bytes()

	// RFC 8291 section 3.4:
	//   PRK_key = HKDF-Extract(salt=auth_secret, IKM=ecdh_secret)
	//   IKM     = HKDF-Expand(PRK_key, "WebPush: info" || 0x00 || ua_pub || as_pub, 32)
	//   PRK     = HKDF-Extract(salt, IKM)
	//   CEK     = HKDF-Expand(PRK, "Content-Encoding: aes128gcm" || 0x00, 16)
	//   NONCE   = HKDF-Expand(PRK, "Content-Encoding: nonce" || 0x00, 12)
	shared, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, fmt.Errorf("webpush: ECDH 失敗：%w", err)
	}
	prkKey, err := hkdf.Extract(sha256.New, shared, auth)
	if err != nil {
		return nil, err
	}
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(uaBytes)+len(asPub))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaBytes...)
	keyInfo = append(keyInfo, asPub...)
	ikm, err := hkdf.Expand(sha256.New, prkKey, string(keyInfo), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}

	// The last (here only) record of aes128gcm ends with delimiter 0x02.
	plaintext := make([]byte, len(payload)+1)
	copy(plaintext, payload)
	plaintext[len(payload)] = 0x02
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, nil)

	// RFC 8188 header: salt(16) || rs(4, big endian) || idlen(1) || keyid(as_pub)
	body := make([]byte, 0, 16+4+1+len(asPub)+len(ciphertext))
	body = append(body, salt...)
	var rs [4]byte
	binary.BigEndian.PutUint32(rs[:], RecordSize)
	body = append(body, rs[:]...)
	body = append(body, byte(len(asPub)))
	body = append(body, asPub...)
	body = append(body, ciphertext...)
	return body, nil
}

// ErrGone reports that a push service no longer knows the subscription
// (HTTP 404/410); the caller should delete the stored subscription.
var ErrGone = errors.New("webpush: 訂閱已失效（push service 回應 404/410）")

// Client sends encrypted Web Push messages.
type Client struct {
	HTTP    *http.Client
	TTL     int
	Urgency string
	Now     func() time.Time
}

// NewClient returns a client with sensible defaults (24h TTL, high urgency).
func NewClient() *Client {
	return &Client{
		HTTP:    &http.Client{Timeout: 20 * time.Second},
		TTL:     86400,
		Urgency: "high",
		Now:     time.Now,
	}
}

// SendResult is the push service's answer to one delivered message.
type SendResult struct {
	// StatusCode is the HTTP status returned by the push service.
	StatusCode int
	// APNSID is Apple's per-request identifier (apns-id header), useful when
	// asking Apple to trace a notification that was accepted but not shown.
	APNSID string
	// APNSUniqueID is Apple's notification identifier (apns-unique-id).
	APNSUniqueID string
}

// Send encrypts payload for sub, signs the VAPID token and POSTs the message
// to the subscription endpoint. It returns the push service's HTTP status.
func (c *Client) Send(ctx context.Context, v *VAPID, sub Subscription, payload []byte) (int, error) {
	res, err := c.SendResult(ctx, v, sub, payload)
	return res.StatusCode, err
}

// SendResult is Send with the push service's response headers.
func (c *Client) SendResult(ctx context.Context, v *VAPID, sub Subscription, payload []byte) (SendResult, error) {
	var out SendResult
	if v == nil {
		return out, errors.New("webpush: 缺少 VAPID 金鑰")
	}
	if err := ValidateSubscription(sub); err != nil {
		return out, err
	}
	body, err := Encrypt(payload, sub.Keys.P256DH, sub.Keys.Auth)
	if err != nil {
		return out, err
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	token, err := v.JWT(strings.TrimSpace(sub.Endpoint), now())
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(sub.Endpoint), bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "vapid t="+token+", k="+v.PublicKey)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	req.Header.Set("TTL", strconv.Itoa(c.TTL))
	if c.Urgency != "" {
		req.Header.Set("Urgency", c.Urgency)
	}
	req.Header.Set("User-Agent", "YehOpenCodeVoice-WebPush")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return out, fmt.Errorf("webpush: 連線 push service 失敗：%w", err)
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	out.StatusCode = resp.StatusCode
	out.APNSID = strings.TrimSpace(resp.Header.Get("apns-id"))
	out.APNSUniqueID = strings.TrimSpace(resp.Header.Get("apns-unique-id"))
	switch {
	case out.StatusCode >= 200 && out.StatusCode < 300:
		return out, nil
	case out.StatusCode == http.StatusNotFound || out.StatusCode == http.StatusGone:
		return out, ErrGone
	default:
		msg := strings.TrimSpace(string(snippet))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return out, fmt.Errorf("webpush: push service 回應 HTTP %d：%s", out.StatusCode, msg)
		}
		return out, fmt.Errorf("webpush: push service 回應 HTTP %d", out.StatusCode)
	}
}
