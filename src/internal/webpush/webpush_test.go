package webpush

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestRFC8291Vector checks our aes128gcm encryption against the worked
// example in RFC 8291 section 5 / appendix A.
func TestRFC8291Vector(t *testing.T) {
	asRaw, _ := b64.DecodeString("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	asPriv, err := ecdh.P256().NewPrivateKey(asRaw)
	if err != nil {
		t.Fatal(err)
	}
	salt, _ := b64.DecodeString("DGv6ra1nlYgDCS1FRnbzlw")
	plaintext := []byte("When I grow up, I want to be a watermelon")
	got, err := encryptWith(plaintext, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4", "BTBZMqHH6r4Tts7J_aSIgg", asPriv, salt)
	if err != nil {
		t.Fatal(err)
	}
	wantB64 := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	want, err := b64.DecodeString(wantB64)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ciphertext mismatch\n got %s\nwant %s", base64.RawURLEncoding.EncodeToString(got), wantB64)
	}
	if len(got) != 86+42+16 {
		t.Fatalf("unexpected body length %d", len(got))
	}
}

func TestEncryptRoundTripAndValidation(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	sub := Subscription{
		Endpoint: "https://push.example.com/abc",
		Keys: Keys{
			P256DH: b64.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   b64.EncodeToString(auth),
		},
	}
	if err := ValidateSubscription(sub); err != nil {
		t.Fatalf("valid subscription rejected: %v", err)
	}
	payload := []byte(`{"title":"OpenCode","body":"✅ 任務完成"}`)
	body, err := Encrypt(payload, sub.Keys.P256DH, sub.Keys.Auth)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decryptForTest(uaPriv, auth, body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("round trip mismatch: %q", got)
	}

	bad := sub
	bad.Endpoint = "http://push.example.com/abc"
	if err := ValidateSubscription(bad); err == nil {
		t.Fatal("plain http endpoint should be rejected")
	}
	bad = sub
	bad.Keys.P256DH = b64.EncodeToString(make([]byte, 65))
	if err := ValidateSubscription(bad); err == nil {
		t.Fatal("invalid p256dh should be rejected")
	}
	bad = sub
	bad.Keys.Auth = "AAAA"
	if err := ValidateSubscription(bad); err == nil {
		t.Fatal("short auth should be rejected")
	}
	if _, err := Encrypt(make([]byte, MaxPlaintext+1), sub.Keys.P256DH, sub.Keys.Auth); err == nil {
		t.Fatal("oversized payload should be rejected")
	}
}

func TestVAPIDJWT(t *testing.T) {
	v, err := GenerateVAPID("")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.PublicKey) != 87 {
		// 65 bytes base64url unpadded is always 87 chars.
		t.Fatalf("unexpected public key length: %d", len(v.PublicKey))
	}
	now := time.Unix(1700000000, 0)
	token, err := v.JWT("https://web.push.apple.com/Q123", now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT parts = %d", len(parts))
	}
	header, _ := b64.DecodeString(parts[0])
	if string(header) != `{"typ":"JWT","alg":"ES256"}` {
		t.Fatalf("header = %s", header)
	}
	claimsJSON, _ := b64.DecodeString(parts[1])
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != "https://web.push.apple.com" {
		t.Fatalf("aud = %q", claims.Aud)
	}
	if claims.Exp != now.Add(12*time.Hour).Unix() {
		t.Fatalf("exp = %d", claims.Exp)
	}
	if !strings.HasPrefix(claims.Sub, "mailto:") {
		t.Fatalf("sub = %q", claims.Sub)
	}
	sig, _ := b64.DecodeString(parts[2])
	if len(sig) != 64 {
		t.Fatalf("signature length = %d", len(sig))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&v.PrivateKey.PublicKey, digest[:], r, s) {
		t.Fatal("ES256 signature did not verify")
	}

	// Persistence round trip.
	loaded, err := LoadVAPID(v.PrivateKeyRaw(), "")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.PublicKey != v.PublicKey {
		t.Fatalf("public key changed after reload")
	}
}

func TestSendToPushService(t *testing.T) {
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	v, err := GenerateVAPID("")
	if err != nil {
		t.Fatal(err)
	}
	var gotBody []byte
	var gotAuth, gotEncoding, gotTTL string
	status := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotEncoding = r.Header.Get("Content-Encoding")
		gotTTL = r.Header.Get("TTL")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer srv.Close()

	sub := Subscription{
		Endpoint: srv.URL + "/push/abc",
		Keys: Keys{
			P256DH: b64.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   b64.EncodeToString(auth),
		},
	}
	client := NewClient()
	client.Now = func() time.Time { return time.Unix(1700000000, 0) }
	payload := []byte(`{"title":"hello"}`)
	code, err := client.Send(t.Context(), v, sub, payload)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("Send: code=%d err=%v", code, err)
	}
	if gotEncoding != "aes128gcm" || gotTTL != "86400" {
		t.Fatalf("headers: encoding=%q ttl=%q", gotEncoding, gotTTL)
	}
	if !strings.HasPrefix(gotAuth, "vapid t=") || !strings.Contains(gotAuth, ", k="+v.PublicKey) {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	got, err := decryptForTest(uaPriv, auth, gotBody)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decrypted payload = %q", got)
	}

	status = http.StatusGone
	if _, err := client.Send(t.Context(), v, sub, payload); !errors.Is(err, ErrGone) {
		t.Fatalf("410 should map to ErrGone, got %v", err)
	}
	status = http.StatusInternalServerError
	if _, err := client.Send(t.Context(), v, sub, payload); err == nil || errors.Is(err, ErrGone) {
		t.Fatalf("500 should be a normal error, got %v", err)
	}
}

// decryptForTest implements the user-agent side of RFC 8291 to verify what we
// send. It is intentionally independent of the production encryption code.
func decryptForTest(uaPriv *ecdh.PrivateKey, auth, body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("body too short")
	}
	salt := body[:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs < 18 {
		return nil, errors.New("bad record size")
	}
	idLen := int(body[20])
	if 21+idLen > len(body) || idLen != 65 {
		return nil, errors.New("bad keyid")
	}
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idLen])
	if err != nil {
		return nil, err
	}
	shared, err := uaPriv.ECDH(asPub)
	if err != nil {
		return nil, err
	}
	prkKey, err := hkdf.Extract(sha256.New, shared, auth)
	if err != nil {
		return nil, err
	}
	info := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	info = append(info, asPub.Bytes()...)
	ikm, err := hkdf.Expand(sha256.New, prkKey, string(info), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, body[21+idLen:], nil)
	if err != nil {
		return nil, err
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("missing 0x02 delimiter")
	}
	return plain[:len(plain)-1], nil
}
