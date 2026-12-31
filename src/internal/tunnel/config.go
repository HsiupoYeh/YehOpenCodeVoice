package tunnel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	AppName = "YehOpenCodeVoice"
	// Version is the YehOpenCodeVoice product release version (overall
	// product version: CLI --version, GUI title/About, startup logs and
	// /__voice/ping). It is managed independently from module and
	// third-party versions.
	Version = "v20261227b"
	// OpenTunnelVersion is the OpenTunnel module version (User-Agent,
	// clientInfo and tunnel startup log). Bump it only when the OpenTunnel
	// module changes; product-only releases keep the previous value.
	OpenTunnelVersion  = "v20261227a"
	ServiceName        = "YehOpenCodeVoice"
	DefaultRoot        = `C:\YehOpenCodeVoice`
	DefaultGatewayAddr = "127.0.0.1:8099"

	DefaultPushQuota = 10
	MinPushQuota     = 1
	MaxPushQuota     = 100
)

// Paths holds every location used by the installed client.
type Paths struct {
	Root    string
	Data    string
	Config  string
	Logs    string
	LogFile string
	URLFile string
}

// DefaultPaths returns the centralized installation layout. The
// YEHOPENCODEVOICE_ROOT override is useful for tests and isolated runs.
func DefaultPaths() Paths {
	root := os.Getenv("YEHOPENCODEVOICE_ROOT")
	if root == "" {
		root = DefaultRoot
	}
	configDir := filepath.Join(root, "config")
	logDir := filepath.Join(root, "logs")
	return Paths{
		Root:    root,
		Data:    filepath.Join(root, "data", "opentunnel"),
		Config:  configDir,
		Logs:    logDir,
		LogFile: filepath.Join(logDir, "voice.log"),
		URLFile: filepath.Join(root, "url.txt"),
	}
}

// Config is the small, declarative route configuration.
type Config struct {
	Profile             string `json:"profile"`
	Route               string `json:"route"`
	Target              string `json:"target"`
	APIBase             string `json:"apiBase"`
	Gateway             string `json:"gateway,omitempty"`
	OpenCodeURL         string `json:"opencodeUrl,omitempty"`
	OpenCodeServiceFile string `json:"opencodeServiceFile,omitempty"`
	// PushQuota is how many automatic completion notifications each device
	// may receive before the page heartbeat or a notification click refills
	// it (1..100, default 10). Invalid values fall back to DefaultPushQuota.
	PushQuota        int  `json:"pushQuota"`
	PushQuotaInvalid bool `json:"-"`
}

func DefaultConfig() Config {
	return Config{
		Profile:   "default",
		Route:     "yeh-voice",
		Target:    DefaultGatewayAddr,
		APIBase:   "https://opentunnel.xyz",
		Gateway:   DefaultGatewayAddr,
		PushQuota: DefaultPushQuota,
	}
}

// EnsureDirs creates the directory layout. Missing configuration is written
// with the default route yeh-voice -> 127.0.0.1:8099 (the local voice gateway).
// The target is a normal config parameter; the voice gateway forwards to
// OpenCode and injects voice.js.
func EnsureDirs(p Paths) error {
	for _, dir := range []string{p.Root, p.Data, filepath.Join(p.Data, "default"), p.Config, p.Logs} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	configFile := filepath.Join(p.Config, "config.json")
	if _, err := os.Stat(configFile); os.IsNotExist(err) {
		data, _ := json.MarshalIndent(DefaultConfig(), "", "  ")
		data = append(data, '\n')
		if err := os.WriteFile(configFile, data, 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", configFile, err)
		}
	}
	return nil
}

// LoadConfig reads config.json and applies defaults to omitted fields.
func LoadConfig(p Paths) (Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(filepath.Join(p.Config, "config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("reading config.json: %w", err)
	}
	// pushQuota is decoded separately so a wrong type (e.g. 10.5 or "10")
	// does not make the whole config unreadable: it falls back to the
	// default and is reported once at engine startup.
	var raw struct {
		Profile             string          `json:"profile"`
		Route               string          `json:"route"`
		Target              string          `json:"target"`
		APIBase             string          `json:"apiBase"`
		Gateway             string          `json:"gateway,omitempty"`
		OpenCodeURL         string          `json:"opencodeUrl,omitempty"`
		OpenCodeServiceFile string          `json:"opencodeServiceFile,omitempty"`
		PushQuota           json.RawMessage `json:"pushQuota"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return cfg, fmt.Errorf("parsing config.json: %w", err)
	}
	cfg.Profile = raw.Profile
	cfg.Route = raw.Route
	cfg.Target = raw.Target
	cfg.APIBase = raw.APIBase
	cfg.Gateway = raw.Gateway
	cfg.OpenCodeURL = raw.OpenCodeURL
	cfg.OpenCodeServiceFile = raw.OpenCodeServiceFile
	cfg.PushQuota = DefaultPushQuota
	if len(raw.PushQuota) > 0 {
		var n int
		if err := json.Unmarshal(raw.PushQuota, &n); err != nil || n < MinPushQuota || n > MaxPushQuota {
			cfg.PushQuota = DefaultPushQuota
			cfg.PushQuotaInvalid = true
		} else {
			cfg.PushQuota = n
		}
	}
	if cfg.Profile == "" {
		cfg.Profile = "default"
	}
	if cfg.Route == "" {
		cfg.Route = "yeh-voice"
	}
	if cfg.Target == "" {
		cfg.Target = DefaultGatewayAddr
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://opentunnel.xyz"
	}
	if cfg.Gateway == "" {
		cfg.Gateway = DefaultGatewayAddr
	}
	if !validLabel(cfg.Profile) {
		return cfg, fmt.Errorf("invalid profile %q", cfg.Profile)
	}
	if !validLabel(cfg.Route) && cfg.Route != "@" {
		return cfg, fmt.Errorf("invalid route %q", cfg.Route)
	}
	return cfg, nil
}

// LogFunc receives one formatted log line (without a trailing newline).
type LogFunc func(line string)

// Logger writes timestamped lines to the application log and an optional UI
// sink. The file is rotated once at 5 MiB.
type Logger struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
	sink LogFunc
}

func NewLogger(path string, sink LogFunc) *Logger {
	l := &Logger{path: path, sink: sink}
	_ = l.open()
	return l
}

func (l *Logger) open() error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if fi, err := f.Stat(); err == nil {
		l.size = fi.Size()
	}
	l.file = f
	return nil
}

// Printf formats and writes one log line.
func (l *Logger) Printf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := time.Now().Format("2006-01-02 15:04:05") + " " + msg
	l.mu.Lock()
	if l.file == nil {
		_ = l.open()
	}
	if l.file != nil {
		if l.size > 5*1024*1024 {
			_ = l.file.Close()
			l.file = nil
			_ = os.Remove(l.path + ".old")
			_ = os.Rename(l.path, l.path+".old")
			_ = l.open()
		}
		if l.file != nil {
			n, _ := l.file.WriteString(line + "\n")
			l.size += int64(n)
			_ = l.file.Sync()
		}
	}
	sink := l.sink
	l.mu.Unlock()
	if sink != nil {
		sink(line)
	}
}

// NilLog discards log lines.
func NilLog(string) {}

// validLabel mirrors the OpenTunnel profile/route rules: lowercase letters,
// digits and interior hyphens, at most 63 characters.
func validLabel(value string) bool {
	if len(value) == 0 || len(value) > 63 {
		return false
	}
	valid := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	if !valid(value[0]) || !valid(value[len(value)-1]) {
		return false
	}
	for i := 1; i < len(value)-1; i++ {
		if !valid(value[i]) && value[i] != '-' {
			return false
		}
	}
	return true
}
