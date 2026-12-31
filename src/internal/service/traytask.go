package service

import (
	"fmt"
	"os/exec"
	"os/user"
	"strings"
	"syscall"

	"golang.org/x/sys/windows/svc/mgr"
)

// TrayTaskName is the per-user scheduled task that starts the tray front-end
// (YehOpenCodeVoice.exe --tray) at logon while the Windows service is
// enabled. It runs with highest privileges so the requireAdministrator GUI
// starts without a UAC prompt.
const TrayTaskName = "YehOpenCodeVoice-Tray"

func runSchtasks(args ...string) (string, error) {
	cmd := exec.Command("schtasks.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("schtasks 失敗: %w (%s)", err, text)
	}
	return text, nil
}

// EnsureTrayTask registers (or updates) the logon task that shows the tray
// icon for the current interactive user. It is called only after the service
// has been installed as automatic and started successfully.
func EnsureTrayTask(exePath string) error {
	current, err := user.Current()
	if err != nil {
		return fmt.Errorf("取得目前使用者失敗: %w", err)
	}
	account := current.Username
	if account == "" {
		return fmt.Errorf("無法判斷目前使用者")
	}
	_, err = runSchtasks(
		"/Create",
		"/TN", TrayTaskName,
		"/TR", fmt.Sprintf("\"%s\" --tray", exePath),
		"/SC", "ONLOGON",
		"/RL", "HIGHEST",
		"/RU", account,
		"/IT",
		"/F",
	)
	if err != nil {
		return fmt.Errorf("建立登入 Tray 工作失敗: %w", err)
	}
	return nil
}

// RemoveTrayTask deletes the logon tray task. A missing task is not an error.
func RemoveTrayTask() error {
	if _, err := runSchtasks("/Query", "/TN", TrayTaskName); err != nil {
		return nil
	}
	if _, err := runSchtasks("/Delete", "/TN", TrayTaskName, "/F"); err != nil {
		return fmt.Errorf("移除登入 Tray 工作失敗: %w", err)
	}
	return nil
}

// TrayEnabled reports whether the tray front-end should be shown for the
// service. It is true only when the service exists and is still configured
// for automatic start. A removed or disabled service must never leave a tray
// icon behind at logon, even if a stale logon task survived.
func TrayEnabled() (bool, error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		if isNotInstalled(err) {
			return false, nil
		}
		return false, fmt.Errorf("開啟服務失敗: %w", err)
	}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil {
		return false, fmt.Errorf("讀取服務設定失敗: %w", err)
	}
	return cfg.StartType == mgr.StartAutomatic, nil
}
