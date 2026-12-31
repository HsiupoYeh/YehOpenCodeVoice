package tunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogPathForUsesLocalDate(t *testing.T) {
	day := time.Date(2026, 12, 31, 23, 59, 0, 0, time.Local)
	got := LogPathFor(`C:\logs`, day)
	want := filepath.Join(`C:\logs`, "voice-2026-12-31.log")
	if got != want {
		t.Fatalf("LogPathFor = %q, want %q", got, want)
	}
}

func TestLoggerWritesDailyFileAndCleansOldLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())

	old := LogPathFor(dir, today.AddDate(0, 0, -7))
	keep := LogPathFor(dir, today.AddDate(0, 0, -6))
	unrelated := filepath.Join(dir, "notes.txt")
	for _, p := range []string{old, keep, unrelated} {
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	logger := NewLogger(dir, nil)
	defer logger.Close()
	logger.Printf("hello %s", "world")

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("7-day-old log should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("6-day-old log should be kept: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file should be kept: %v", err)
	}
	data, err := os.ReadFile(LogPathFor(dir, now))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.HasSuffix(text, "hello world\n") {
		t.Fatalf("today's log missing message: %q", text)
	}
}
