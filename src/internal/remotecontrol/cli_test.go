package remotecontrol

import (
	"os"
	"path/filepath"
	"testing"

	"yehopencodevoice/internal/tunnel"
)

func TestCheckEgoDefaultInstall(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "ego", "active_version_dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ego := filepath.Join(dir, "ego-browser.exe")
	if err := os.WriteFile(ego, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	verFile := filepath.Join(home, ".local", "share", "ego", "lite_running_version")
	verPath := `C:\Program Files\Citro Labs\ego lite\Application\0.6.6.32`
	if err := os.WriteFile(verFile, []byte(verPath), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("YEHOPENCODEVOICE_EGO_BROWSER", "")
	got, err := locateEgoBrowser()
	if err != nil {
		t.Fatalf("locateEgoBrowser: %v", err)
	}
	if got != ego {
		t.Fatalf("locateEgoBrowser = %q, want %q", got, ego)
	}
	if v := egoLiteVersion(got); v != "0.6.6.32" {
		t.Fatalf("egoLiteVersion = %q, want 0.6.6.32", v)
	}
	if code := runCheck(); code != 0 {
		t.Fatalf("runCheck = %d, want 0", code)
	}
}

func TestCheckEgoRejectsPortableOnPath(t *testing.T) {
	home := t.TempDir()
	portable := t.TempDir()
	if err := os.WriteFile(filepath.Join(portable, "ego-browser.exe"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("YEHOPENCODEVOICE_EGO_BROWSER", "")
	t.Setenv("PATH", portable+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got, err := locateEgoBrowser(); err == nil {
		t.Fatalf("portable ego-browser on PATH was accepted: %q", got)
	}
	if code := runCheck(); code != 1 {
		t.Fatalf("runCheck = %d, want 1 when ego lite is not installed at the default location", code)
	}
}

func TestEgoLiteStatusMissing(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("YEHOPENCODEVOICE_EGO_BROWSER", "")
	ok, ver := egoLiteStatus()
	if ok || ver != "" {
		t.Fatalf("egoLiteStatus without install = (%v, %q), want (false, \"\")", ok, ver)
	}
}

func TestRunCLICheckHelp(t *testing.T) {
	if code := RunCLI([]string{"check", "--help"}, tunnel.Paths{}); code != 0 {
		t.Fatalf("RunCLI check --help = %d, want 0", code)
	}
}
