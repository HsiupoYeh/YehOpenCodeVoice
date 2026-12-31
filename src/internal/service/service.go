package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"yehopencodevoice/internal/tunnel"
)

const (
	Name        = tunnel.ServiceName
	DisplayName = "YehOpenCodeVoice"
	Description = "YehOpenCodeVoice - OpenTunnel public HTTPS gateway for OpenCode with browser voice input (SenseVoice WASM) and one-time device pairing."
)

func isNotInstalled(err error) bool {
	return errors.Is(err, error(windows.ERROR_SERVICE_DOES_NOT_EXIST))
}

// IsInstalled reports whether the SCM service exists.
func IsInstalled() (bool, error) {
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
		return false, fmt.Errorf("查詢服務失敗: %w", err)
	}
	defer s.Close()
	return true, nil
}

// Status returns whether the service is installed and its current SCM state.
func Status() (installed bool, state svc.State, err error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, svc.Stopped, fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		if isNotInstalled(err) {
			return false, svc.Stopped, nil
		}
		return false, svc.Stopped, fmt.Errorf("查詢服務失敗: %w", err)
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return true, svc.Stopped, fmt.Errorf("查詢服務狀態失敗: %w", err)
	}
	return true, st.State, nil
}

// Install registers the service as automatic and starts it. If it is already
// installed, its configuration is repaired and it is started.
func Install(exePath string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(Name)
	if err != nil {
		if !isNotInstalled(err) {
			return fmt.Errorf("開啟服務失敗: %w", err)
		}
		cfg := mgr.Config{
			DisplayName: DisplayName,
			Description: Description,
			StartType:   mgr.StartAutomatic,
		}
		s, err = m.CreateService(Name, exePath, cfg, "--service")
		if err != nil {
			return fmt.Errorf("建立服務失敗: %w", err)
		}
		defer s.Close()
	} else {
		defer s.Close()
		cfg, cfgErr := s.Config()
		if cfgErr != nil {
			return fmt.Errorf("讀取服務設定失敗: %w", cfgErr)
		}
		cfg.BinaryPathName = fmt.Sprintf("\"%s\" --service", exePath)
		cfg.StartType = mgr.StartAutomatic
		cfg.DisplayName = DisplayName
		cfg.Description = Description
		if err := s.UpdateConfig(cfg); err != nil {
			return fmt.Errorf("更新服務設定失敗: %w", err)
		}
	}
	if err := startService(s); err != nil {
		return err
	}
	// The service is now installed as automatic. Register the per-user logon
	// task so the tray icon appears after the next logon.
	if err := EnsureTrayTask(exePath); err != nil {
		return fmt.Errorf("Windows 服務已啟用，但%v", err)
	}
	return nil
}

func startService(s *mgr.Service) error {
	st, err := s.Query()
	if err == nil && st.State == svc.Running {
		return nil
	}
	if err := s.Start(); err != nil {
		if !errors.Is(err, error(windows.ERROR_SERVICE_ALREADY_RUNNING)) {
			return fmt.Errorf("啟動服務失敗: %w", err)
		}
	}
	return waitState(s, svc.Running, 15*time.Second)
}

// Start starts the installed service.
func Start() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		if isNotInstalled(err) {
			return errors.New("Windows 服務尚未啟用")
		}
		return fmt.Errorf("開啟服務失敗: %w", err)
	}
	defer s.Close()
	return startService(s)
}

func waitState(s *mgr.Service, want svc.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return fmt.Errorf("查詢服務狀態失敗: %w", err)
		}
		if st.State == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待服務狀態逾時（目前：%d）", st.State)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Stop stops the service if it is running.
func Stop() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		if isNotInstalled(err) {
			return nil
		}
		return fmt.Errorf("開啟服務失敗: %w", err)
	}
	defer s.Close()
	return stopService(s)
}

func stopService(s *mgr.Service) error {
	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("查詢服務狀態失敗: %w", err)
	}
	if st.State == svc.Stopped {
		return nil
	}
	if _, err := s.Control(svc.Stop); err != nil {
		// 1062: service is not active; treat as stopped.
		if !errors.Is(err, error(windows.ERROR_SERVICE_NOT_ACTIVE)) {
			return fmt.Errorf("停止服務失敗: %w", err)
		}
		return nil
	}
	return waitState(s, svc.Stopped, 20*time.Second)
}

// StopAndRemove stops the service and removes it from the SCM. Local
// identity, configuration and logs are kept.
func StopAndRemove() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("連線到服務管理員失敗: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		if isNotInstalled(err) {
			_ = RemoveTrayTask()
			return nil
		}
		return fmt.Errorf("開啟服務失敗: %w", err)
	}
	defer s.Close()
	if err := stopService(s); err != nil {
		return err
	}
	if err := s.Delete(); err != nil {
		if !errors.Is(err, error(windows.ERROR_SERVICE_MARKED_FOR_DELETE)) {
			return fmt.Errorf("移除服務失敗: %w", err)
		}
	}
	if err := RemoveTrayTask(); err != nil {
		return err
	}
	return nil
}

// runHandler implements svc.Handler for the same executable launched with
// --service.
type runHandler struct {
	run  func(ctx context.Context, logf func(string, ...any)) error
	logf func(string, ...any)
}

func (h *runHandler) Execute(args []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.run(ctx, h.logf)
	}()
	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}

	for {
		select {
		case err := <-errCh:
			if err != nil {
				h.logf("YehOpenCodeVoice 引擎結束：%v", err)
				return false, 1
			}
			h.logf("YehOpenCodeVoice 引擎已停止")
			return false, 0
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				changes <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				h.logf("收到停止服務要求，正在關閉 YehOpenCodeVoice 引擎…")
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-errCh:
					h.logf("YehOpenCodeVoice 引擎已停止")
				case <-time.After(20 * time.Second):
					h.logf("關閉 YehOpenCodeVoice 引擎逾時，仍結束服務")
				}
				return false, 0
			}
		}
	}
}

// Run connects the executable to the Windows Service Control Manager. It does
// not return until the service stops.
func Run(run func(ctx context.Context, logf func(string, ...any)) error, logf func(string, ...any)) error {
	handler := &runHandler{run: run, logf: logf}
	return svc.Run(Name, handler)
}
