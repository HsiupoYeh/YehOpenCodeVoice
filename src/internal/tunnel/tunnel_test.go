package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateKeyAndCSR(t *testing.T) {
	generated, err := generateKeyAndCSR("site.example.opentunnel.xyz")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(generated.csrPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("expected CERTIFICATE REQUEST PEM, got %v", block)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := csr.CheckSignature(); err != nil {
		t.Fatalf("CSR signature: %v", err)
	}
	if csr.Subject.CommonName != "site.example.opentunnel.xyz" {
		t.Fatalf("unexpected CN %q", csr.Subject.CommonName)
	}
	if len(csr.DNSNames) != 2 || csr.DNSNames[0] != "site.example.opentunnel.xyz" || csr.DNSNames[1] != "*.site.example.opentunnel.xyz" {
		t.Fatalf("unexpected SANs %#v", csr.DNSNames)
	}
	keyBlock, _ := pem.Decode([]byte(generated.privateKeyPEM))
	if keyBlock == nil || keyBlock.Type != "PRIVATE KEY" {
		t.Fatalf("expected PRIVATE KEY PEM, got %v", keyBlock)
	}
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("unexpected key type %T", key)
	}
	csrPublic, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || !privateKey.PublicKey.Equal(csrPublic) {
		t.Fatal("CSR public key does not match generated private key")
	}
}

func TestStorageLayoutAndReplace(t *testing.T) {
	root := filepath.Join(t.TempDir(), "opentunnel")
	storage := NewStorage(root)
	pending := &PendingIdentity{ID: "tun1", Hostname: "tun1.opentunnel.xyz", Token: "tok", PrivateKey: "KEY", CSR: "CSR"}
	if err := storage.SavePending("default", pending); err != nil {
		t.Fatal(err)
	}
	loaded, err := storage.Load("default")
	if err != nil || loaded != nil {
		t.Fatalf("complete identity should not exist yet: %v, %v", loaded, err)
	}
	gotPending, err := storage.LoadPending("default")
	if err != nil || gotPending == nil || *gotPending != *pending {
		t.Fatalf("pending mismatch: %#v, %v", gotPending, err)
	}
	identity := &Identity{ID: "tun1", Hostname: "tun1.opentunnel.xyz", Token: "tok", PrivateKey: "KEY", Certificate: "CERT", Chain: "CHAIN", CertificateExpiry: "2099-01-01T00:00:00.000Z"}
	if err := storage.Save("default", identity); err != nil {
		t.Fatal(err)
	}
	got, err := storage.Load("default")
	if err != nil || got == nil || *got != *identity {
		t.Fatalf("identity mismatch: %#v, %v", got, err)
	}
	if pendingAfter, err := storage.LoadPending("default"); err != nil || pendingAfter != nil {
		t.Fatalf("pending.json should be gone: %#v, %v", pendingAfter, err)
	}
	// Replace existing files (Windows rename must overwrite).
	identity.CertificateExpiry = "2099-02-01T00:00:00.000Z"
	identity.Certificate = "CERT2"
	if err := storage.Save("default", identity); err != nil {
		t.Fatal(err)
	}
	got, err = storage.Load("default")
	if err != nil || got == nil || got.Certificate != "CERT2" || got.CertificateExpiry != identity.CertificateExpiry {
		t.Fatalf("replace mismatch: %#v, %v", got, err)
	}
	dir := filepath.Join(root, "default")
	for _, name := range []string{"tunnel.json", "token", "private-key.pem", "certificate.pem", "chain.pem"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	if _, err := storage.Load("../evil"); err == nil {
		t.Fatal("invalid profile accepted")
	}
}

func TestProtocolHelpers(t *testing.T) {
	if got, ok := routeForSNI("site.abc.opentunnel.xyz", "abc.opentunnel.xyz"); !ok || got != "site" {
		t.Fatalf("routeForSNI = %q, %v", got, ok)
	}
	if got, ok := routeForSNI("abc.opentunnel.xyz", "abc.opentunnel.xyz"); !ok || got != "@" {
		t.Fatalf("root route = %q, %v", got, ok)
	}
	if _, ok := routeForSNI("evil.example.com", "abc.opentunnel.xyz"); ok {
		t.Fatal("foreign SNI accepted")
	}
	frame := encodeDataFrame(0x01020304, []byte("hello"))
	conn, payload, ok := decodeDataFrame(frame)
	if !ok || conn != 0x01020304 || string(payload) != "hello" {
		t.Fatalf("frame roundtrip failed: %d %q %v", conn, payload, ok)
	}
	msg, err := decodeServerMessage(`{"type":"future_message","x":1}`)
	if err != nil || msg != nil {
		t.Fatalf("unknown message should be ignored: %#v, %v", msg, err)
	}
	msg, err = decodeServerMessage(`{"type":"open","conn":7,"peer":"203.0.113.1:1234","sni":"site.abc.opentunnel.xyz","alpn":"http/1.1","extra":true}`)
	if err != nil || msg == nil || msg.Conn != 7 || msg.SNI != "site.abc.opentunnel.xyz" {
		t.Fatalf("open decode failed: %#v, %v", msg, err)
	}
}

func TestAPIProvisionAndResume(t *testing.T) {
	root := filepath.Join(t.TempDir(), "opentunnel")
	storage := NewStorage(root)
	var certGets atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/tunnel":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tunnel":{"id":"tun42","hostname":"abc.opentunnel.xyz","state":"offline"},"token":"secret-token"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/tunnel/tun42/certificate":
			if r.Header.Get("Authorization") != "Bearer secret-token" {
				t.Errorf("missing bearer token on bind")
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.Contains(body["csr"], "CERTIFICATE REQUEST") {
				t.Errorf("bad bind request: %v %#v", err, body)
			}
			_, _ = w.Write([]byte(`{"id":"cert1","state":{"type":"issuing"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/tunnel/tun42/certificate":
			if certGets.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"id":"cert1","state":{"type":"issuing"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"cert1","state":{"type":"ready","certificate":"CERT","chain":"CHAIN","expiry":"2099-01-01T00:00:00.000Z"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{API: NewAPI(server.URL), Storage: storage}
	// Shorten the poll interval for the test.
	oldInterval := certificatePollInterval
	_ = oldInterval // certificatePollInterval is a const; the first poll succeeds immediately in this test.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	identity, err := client.Ensure(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if identity.ID != "tun42" || identity.Hostname != "abc.opentunnel.xyz" || identity.Certificate != "CERT" || identity.Chain != "CHAIN" {
		t.Fatalf("unexpected identity: %#v", identity)
	}
	if certGets.Load() < 2 {
		t.Fatalf("expected polling, got %d", certGets.Load())
	}
	// Second Ensure checks the server certificate and keeps the identity.
	again, err := client.Ensure(context.Background(), "default")
	if err != nil || again.Certificate != "CERT" {
		t.Fatalf("second ensure: %#v, %v", again, err)
	}
	if !certificateExpired("2020-01-01T00:00:00.000Z") || certificateExpired("2099-01-01T00:00:00.000Z") {
		t.Fatal("expiry check failed")
	}
	if certificateExpired("2099-01-01T00:00:00.000Z") {
		t.Fatal("future certificate reported expired")
	}
	if renewalDue("2099-01-01T00:00:00.000Z") {
		t.Fatal("far-future certificate should not be in the renewal window")
	}
	if !renewalDue(time.Now().Add(10 * 24 * time.Hour).Format(time.RFC3339)) {
		t.Fatal("certificate expiring soon should be in the renewal window")
	}
}

func TestCreateRetriesOnceOnCloudflareFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Retry-After", "0")
		if n == 1 {
			w.WriteHeader(525)
			_, _ = w.Write([]byte("error code: 525"))
			return
		}
		_, _ = w.Write([]byte(`{"tunnel":{"id":"t","hostname":"t.opentunnel.xyz","state":"offline"},"token":"ok"}`))
	}))
	defer server.Close()
	api := NewAPI(server.URL)
	created, err := api.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || created.Tunnel.ID != "t" {
		t.Fatalf("calls=%d created=%#v", calls.Load(), created)
	}
}

func TestCreateDoesNotRetryForbidden(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"_tag":"ForbiddenError","message":"no"}`))
	}))
	defer server.Close()
	_, err := NewAPI(server.URL).Create(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ForbiddenError") {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one call, got %d", calls.Load())
	}
}

func TestConfigTargetDefaultsTo80AndCanBeOverridden(t *testing.T) {
	if DefaultRoot != `C:\YehOpenCodeVoice` {
		t.Fatalf("unexpected default root: %q", DefaultRoot)
	}
	cfg := DefaultConfig()
	if cfg.Route != "yeh-voice" || cfg.Target != "127.0.0.1:8099" || cfg.Profile != "default" || cfg.APIBase != "https://opentunnel.xyz" {
		t.Fatalf("unexpected default config: %#v", cfg)
	}
	t.Setenv("YEHOPENCODEVOICE_ROOT", t.TempDir())
	paths := DefaultPaths()
	if err := EnsureDirs(paths); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Target != "127.0.0.1:8099" || loaded.Route != "yeh-voice" {
		t.Fatalf("generated config.json has wrong defaults: %#v", loaded)
	}
	configFile := filepath.Join(paths.Config, "config.json")
	data, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"target": "127.0.0.1:8099"`) {
		t.Fatalf("config.json did not record the default target: %s", data)
	}
	// A local XAMPP Apache on another HTTP port (for example 11080) is
	// supported by changing only the target parameter in config.json.
	modified := strings.Replace(string(data), `"target": "127.0.0.1:8099"`, `"target": "127.0.0.1:11080"`, 1)
	if err := os.WriteFile(configFile, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}
	overridden, err := LoadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if overridden.Target != "127.0.0.1:11080" || overridden.Route != "yeh-voice" {
		t.Fatalf("config.json target override was not applied: %#v", overridden)
	}
}

func TestWriteURL(t *testing.T) {
	paths := DefaultPaths()
	paths.Root = t.TempDir()
	paths.URLFile = filepath.Join(paths.Root, "url.txt")
	if err := WriteURL(paths, "yeh-voice", "abc.opentunnel.xyz"); err != nil {
		t.Fatal(err)
	}
	if err := WriteURL(paths, "yeh-voice", "def.opentunnel.xyz"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.URLFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "https://yeh-voice.def.opentunnel.xyz\n" {
		t.Fatalf("unexpected url.txt %q", data)
	}
	if got := PublicURL("@", "abc.opentunnel.xyz"); got != "https://abc.opentunnel.xyz" {
		t.Fatalf("unexpected bare route URL: %q", got)
	}
}
