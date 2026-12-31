package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

const certificatePollInterval = 2 * time.Second

// Client handles OpenTunnel identity provisioning, resumption and renewal.
type Client struct {
	API     *API
	Storage *Storage
	Logf    func(format string, args ...any)
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// Ensure returns a usable identity, provisioning a new tunnel if necessary.
// Existing identities are checked against the API so server-side renewals and
// failed certificates are handled before connecting.
func (c *Client) Ensure(ctx context.Context, profile string) (*Identity, error) {
	existing, err := c.Storage.Load(profile)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		if pending, err := c.Storage.LoadPending(profile); err != nil {
			return nil, err
		} else if pending != nil {
			c.logf("恢復中斷的憑證申請：tunnel %s", pending.ID)
			return c.complete(ctx, profile, pending)
		}
		return c.create(ctx, profile)
	}

	info, err := c.API.Certificate(ctx, existing.Token, existing.ID)
	if err != nil {
		if IsTransient(err) && !certificateExpired(existing.CertificateExpiry) {
			c.logf("暫時無法向 OpenTunnel 查詢憑證，沿用本機未過期的憑證")
			return existing, nil
		}
		return nil, err
	}
	switch info.State.Type {
	case "ready":
		if info.State.Certificate != existing.Certificate {
			renewed := *existing
			renewed.Certificate = info.State.Certificate
			renewed.Chain = info.State.Chain
			renewed.CertificateExpiry = info.State.Expiry
			if err := c.Storage.Save(profile, &renewed); err != nil {
				return nil, err
			}
			c.logf("已套用 OpenTunnel 伺服器更新後的憑證（到期：%s）", renewed.CertificateExpiry)
			return &renewed, nil
		}
		return existing, nil
	case "failed":
		c.logf("既有憑證狀態為 failed，重新申請憑證")
		return c.provision(ctx, profile, existing.ID, existing.Hostname, existing.Token)
	default:
		return existing, nil
	}
}

func (c *Client) create(ctx context.Context, profile string) (*Identity, error) {
	created, err := c.API.Create(ctx)
	if err != nil {
		return nil, fmt.Errorf("建立 tunnel 失敗: %w", err)
	}
	c.logf("已建立 tunnel：%s（%s）", created.Tunnel.ID, created.Tunnel.Hostname)
	if created.Tunnel.ID == "" || created.Tunnel.Hostname == "" || created.Token == "" {
		return nil, errors.New("建立 tunnel 失敗: 伺服器回應缺少 id、hostname 或 token")
	}
	return c.provision(ctx, profile, created.Tunnel.ID, created.Tunnel.Hostname, created.Token)
}

type generatedKey struct {
	privateKeyPEM string
	csrPEM        string
}

func generateKeyAndCSR(hostname string) (*generatedKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("產生 ECDSA P-256 金鑰失敗: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("編碼私鑰失敗: %w", err)
	}
	template := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: hostname},
		DNSNames:           []string{hostname, "*." + hostname},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, fmt.Errorf("建立 CSR 失敗: %w", err)
	}
	return &generatedKey{
		privateKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		csrPEM:        string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
	}, nil
}

func (c *Client) provision(ctx context.Context, profile, id, hostname, token string) (*Identity, error) {
	generated, err := generateKeyAndCSR(hostname)
	if err != nil {
		return nil, err
	}
	pending := &PendingIdentity{
		ID:         id,
		Hostname:   hostname,
		Token:      token,
		PrivateKey: generated.privateKeyPEM,
		CSR:        generated.csrPEM,
	}
	if err := c.Storage.SavePending(profile, pending); err != nil {
		return nil, err
	}
	return c.complete(ctx, profile, pending)
}

func (c *Client) complete(ctx context.Context, profile string, pending *PendingIdentity) (*Identity, error) {
	if _, err := c.API.BindCertificate(ctx, pending.Token, pending.ID, pending.CSR); err != nil {
		var apiErr *APIError
		if !(errors.As(err, &apiErr) && apiErr.Tag == "CertificateInProgressError") {
			return nil, fmt.Errorf("送出 CSR 失敗: %w", err)
		}
	}
	c.logf("已送出 CSR，等待 OpenTunnel 簽發憑證…")
	for {
		info, err := c.API.Certificate(ctx, pending.Token, pending.ID)
		if err != nil {
			return nil, fmt.Errorf("查詢憑證狀態失敗: %w", err)
		}
		switch info.State.Type {
		case "ready":
			if info.State.Certificate == "" || info.State.Chain == "" || info.State.Expiry == "" {
				return nil, errors.New("憑證簽發失敗: 伺服器回應缺少 certificate、chain 或 expiry")
			}
			identity := &Identity{
				ID:                pending.ID,
				Hostname:          pending.Hostname,
				Token:             pending.Token,
				PrivateKey:        pending.PrivateKey,
				Certificate:       info.State.Certificate,
				Chain:             info.State.Chain,
				CertificateExpiry: info.State.Expiry,
			}
			if err := c.Storage.Save(profile, identity); err != nil {
				return nil, err
			}
			c.logf("憑證已簽發（到期：%s）", identity.CertificateExpiry)
			return identity, nil
		case "failed":
			reason := info.State.Reason
			if reason == "" {
				reason = "未知原因"
			}
			return nil, fmt.Errorf("憑證簽發失敗: %s", reason)
		case "challenge", "issuing":
			if err := sleepContext(ctx, certificatePollInterval); err != nil {
				return nil, err
			}
		default:
			// Forward compatible: treat unknown states as still processing.
			if err := sleepContext(ctx, certificatePollInterval); err != nil {
				return nil, err
			}
		}
	}
}

func parseExpiry(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func certificateExpired(expiry string) bool {
	t, ok := parseExpiry(expiry)
	if !ok {
		return true
	}
	return !t.After(time.Now())
}

func renewalDue(expiry string) bool {
	t, ok := parseExpiry(expiry)
	if !ok {
		return true
	}
	return time.Until(t) < 30*24*time.Hour
}
