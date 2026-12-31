package tunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPushQuotaConfigLoading(t *testing.T) {
	if DefaultConfig().PushQuota != 10 {
		t.Fatalf("default pushQuota = %d, want 10", DefaultConfig().PushQuota)
	}
	cases := []struct {
		name        string
		body        string
		want        int
		wantInvalid bool
	}{
		{"omitted", `{"route":"yeh-voice","target":"127.0.0.1:8099"}`, 10, false},
		{"one", `{"pushQuota":1}`, 1, false},
		{"fifty", `{"pushQuota": 50}`, 50, false},
		{"max", `{"pushQuota":100}`, 100, false},
		{"zero", `{"pushQuota":0}`, 10, true},
		{"negative", `{"pushQuota":-3}`, 10, true},
		{"too-big", `{"pushQuota":101}`, 10, true},
		{"fraction", `{"pushQuota":10.5}`, 10, true},
		{"string", `{"pushQuota":"10"}`, 10, true},
		{"null", `{"pushQuota":null}`, 10, true},
		{"bool", `{"pushQuota":true}`, 10, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("YEHOPENCODEVOICE_ROOT", root)
			paths := DefaultPaths()
			if err := EnsureDirs(paths); err != nil {
				t.Fatal(err)
			}
			cfgFile := filepath.Join(paths.Config, "config.json")
			if err := os.WriteFile(cfgFile, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(paths)
			if err != nil {
				t.Fatalf("LoadConfig returned an error for %s: %v", tc.name, err)
			}
			if cfg.PushQuota != tc.want || cfg.PushQuotaInvalid != tc.wantInvalid {
				t.Fatalf("%s: got quota=%d invalid=%v, want %d/%v", tc.name, cfg.PushQuota, cfg.PushQuotaInvalid, tc.want, tc.wantInvalid)
			}
			if tc.name == "omitted" {
				// Other fields still load normally.
				if cfg.Route != "yeh-voice" || cfg.Target != "127.0.0.1:8099" {
					t.Fatalf("other fields lost: %+v", cfg)
				}
			}
		})
	}

	// EnsureDirs writes pushQuota into a fresh config.json, and it round-trips.
	root := t.TempDir()
	t.Setenv("YEHOPENCODEVOICE_ROOT", root)
	paths := DefaultPaths()
	if err := EnsureDirs(paths); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(paths.Config, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"pushQuota": 10`) {
		t.Fatalf("generated config.json missing pushQuota: %s", data)
	}
	cfg, err := LoadConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PushQuota != 10 || cfg.PushQuotaInvalid {
		t.Fatalf("generated config.json loaded with quota=%d invalid=%v", cfg.PushQuota, cfg.PushQuotaInvalid)
	}
}
