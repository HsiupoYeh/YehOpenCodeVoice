package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Identity is a provisioned tunnel and its certificate material. The file
// layout matches the official OpenTunnel TypeScript SDK and Rust CLI.
type Identity struct {
	ID                string
	Hostname          string
	Token             string
	PrivateKey        string
	Certificate       string
	Chain             string
	CertificateExpiry string
}

// PendingIdentity is a tunnel whose certificate has been requested but not
// issued yet.
type PendingIdentity struct {
	ID         string
	Hostname   string
	Token      string
	PrivateKey string
	CSR        string
}

type tunnelFile struct {
	ID                string `json:"id"`
	Hostname          string `json:"hostname"`
	CertificateExpiry string `json:"certificateExpiry"`
}

type pendingFile struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	CSR      string `json:"csr"`
}

// Storage manages <root>/<profile>/ files.
type Storage struct {
	root string
}

func NewStorage(root string) *Storage {
	return &Storage{root: root}
}

func (s *Storage) Root() string {
	return s.root
}

func (s *Storage) profileDir(profile string) (string, error) {
	if profile == "@" || !validLabel(profile) {
		return "", fmt.Errorf("invalid profile name %q: use lowercase letters, numbers, and hyphens", profile)
	}
	return filepath.Join(s.root, profile), nil
}

func readOptional(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return data, true, nil
}

func readJSONFile(path string, target any) (bool, error) {
	data, ok, err := readOptional(path)
	if err != nil || !ok {
		return ok, err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return false, fmt.Errorf("invalid stored data in %s: %w", path, err)
	}
	return true, nil
}

func writeSecretFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replacing %s: %w", path, err)
	}
	return nil
}

func jsonBytes(v any) []byte {
	data, _ := json.MarshalIndent(v, "", "  ")
	return append(data, '\n')
}

// Load returns the complete identity for a profile, or nil when absent.
func (s *Storage) Load(profile string) (*Identity, error) {
	dir, err := s.profileDir(profile)
	if err != nil {
		return nil, err
	}
	var meta tunnelFile
	ok, err := readJSONFile(filepath.Join(dir, "tunnel.json"), &meta)
	if err != nil || !ok {
		return nil, err
	}
	incomplete := func(what string) error {
		return fmt.Errorf("incomplete tunnel identity for '%s': missing %s", profile, what)
	}
	token, ok, err := readOptional(filepath.Join(dir, "token"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("token")
	}
	key, ok, err := readOptional(filepath.Join(dir, "private-key.pem"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("private-key.pem")
	}
	cert, ok, err := readOptional(filepath.Join(dir, "certificate.pem"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("certificate.pem")
	}
	chain, ok, err := readOptional(filepath.Join(dir, "chain.pem"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("chain.pem")
	}
	return &Identity{
		ID:                meta.ID,
		Hostname:          meta.Hostname,
		Token:             strings.TrimSpace(string(token)),
		PrivateKey:        string(key),
		Certificate:       string(cert),
		Chain:             string(chain),
		CertificateExpiry: meta.CertificateExpiry,
	}, nil
}

// LoadPending returns an interrupted provisioning request, if any.
func (s *Storage) LoadPending(profile string) (*PendingIdentity, error) {
	dir, err := s.profileDir(profile)
	if err != nil {
		return nil, err
	}
	var meta pendingFile
	ok, err := readJSONFile(filepath.Join(dir, "pending.json"), &meta)
	if err != nil || !ok {
		return nil, err
	}
	incomplete := func(what string) error {
		return fmt.Errorf("incomplete pending tunnel identity for '%s': missing %s", profile, what)
	}
	token, ok, err := readOptional(filepath.Join(dir, "token"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("token")
	}
	key, ok, err := readOptional(filepath.Join(dir, "private-key.pem"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, incomplete("private-key.pem")
	}
	return &PendingIdentity{
		ID:         meta.ID,
		Hostname:   meta.Hostname,
		Token:      strings.TrimSpace(string(token)),
		PrivateKey: string(key),
		CSR:        meta.CSR,
	}, nil
}

// SavePending stores the key, token and CSR before asking for a certificate,
// so an interrupted provision can resume without creating another tunnel.
func (s *Storage) SavePending(profile string, p *PendingIdentity) error {
	dir, err := s.profileDir(profile)
	if err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "token"), []byte(p.Token+"\n")); err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "private-key.pem"), []byte(p.PrivateKey)); err != nil {
		return err
	}
	meta := pendingFile{ID: p.ID, Hostname: p.Hostname, CSR: p.CSR}
	return writeSecretFile(filepath.Join(dir, "pending.json"), jsonBytes(meta))
}

// Save atomically stores a complete identity and removes pending.json.
func (s *Storage) Save(profile string, id *Identity) error {
	dir, err := s.profileDir(profile)
	if err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "token"), []byte(id.Token+"\n")); err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "private-key.pem"), []byte(id.PrivateKey)); err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "certificate.pem"), []byte(id.Certificate)); err != nil {
		return err
	}
	if err := writeSecretFile(filepath.Join(dir, "chain.pem"), []byte(id.Chain)); err != nil {
		return err
	}
	meta := tunnelFile{ID: id.ID, Hostname: id.Hostname, CertificateExpiry: id.CertificateExpiry}
	if err := writeSecretFile(filepath.Join(dir, "tunnel.json"), jsonBytes(meta)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, "pending.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing pending.json: %w", err)
	}
	return nil
}

// PublicHostname returns the hostname visitors use for a route on a tunnel
// hostname. The default route is "yeh-voice"; route "@" is the bare hostname.
func PublicHostname(route, hostname string) string {
	if route == "" {
		route = "yeh-voice"
	}
	if route == "@" {
		return hostname
	}
	return route + "." + hostname
}

// PublicURL is the HTTPS URL visitors open for a route on a tunnel.
func PublicURL(route, hostname string) string {
	return "https://" + PublicHostname(route, hostname)
}

// WriteURL replaces url.txt with the current public URL for the route.
func WriteURL(p Paths, route, hostname string) error {
	url := PublicURL(route, hostname)
	if err := os.MkdirAll(filepath.Dir(p.URLFile), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", p.URLFile, os.Getpid())
	if err := os.WriteFile(tmp, []byte(url+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", p.URLFile, err)
	}
	if err := os.Rename(tmp, p.URLFile); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replacing %s: %w", p.URLFile, err)
	}
	return nil
}
