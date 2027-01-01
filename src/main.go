package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"yehopencodevoice/internal/app"
	"yehopencodevoice/internal/engine"
	"yehopencodevoice/internal/opencode"
	"yehopencodevoice/internal/remotecontrol"
	"yehopencodevoice/internal/service"
	"yehopencodevoice/internal/tunnel"
)

func executablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

func loadConfig(paths tunnel.Paths, logger *tunnel.Logger) tunnel.Config {
	cfg, err := tunnel.LoadConfig(paths)
	if err != nil {
		logger.Printf("讀取設定失敗，改用預設值：%v", err)
		cfg = tunnel.DefaultConfig()
	}
	if strings.TrimSpace(cfg.Gateway) == "" {
		cfg.Gateway = tunnel.DefaultGatewayAddr
	}
	cfg.Target = cfg.Gateway
	return cfg
}

// runPairCLI prints a freshly minted one-time pairing link (and a terminal QR)
// on the public tunnel origin. The code is created by the OpenCode service
// itself; the engine only supplies the public host.
func runPairCLI(paths tunnel.Paths) {
	cfg := loadConfig(paths, tunnel.NewLogger(paths.Logs, nil))
	svc, err := opencode.Discover(cfg.OpenCodeServiceFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if strings.TrimSpace(cfg.OpenCodeURL) != "" {
		svc.URL = cfg.OpenCodeURL
	}
	client := opencode.NewClient(svc)
	ctx, cancel := context.WithTimeout(context.Background(), 10_000_000_000)
	defer cancel()
	p, err := client.CreatePairing(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "產生配對碼失敗：", err)
		os.Exit(1)
	}
	data, err := os.ReadFile(paths.URLFile)
	publicURL := strings.TrimSpace(string(data))
	if err != nil || publicURL == "" {
		fmt.Fprintln(os.Stderr, "尚未取得公開網址（請先啟動 YehOpenCodeVoice 並確認已連上 OpenTunnel）。")
		os.Exit(1)
	}
	link, err := opencode.PublicPairURL(publicURL, p.Code)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("OpenCode 一次性配對連結（有效期限約", p.ExpiresIn, "秒，僅可使用一次）：")
	fmt.Println(link)
	fmt.Println()
	if qr, qerr := makeTerminalQR(link); qerr == nil {
		fmt.Println(qr)
	}
	_ = os.WriteFile(filepath.Join(paths.Root, "pair-url.txt"), []byte(link+"\n"), 0o600)
}

func main() {
	paths := tunnel.DefaultPaths()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version":
			attachConsole()
			fmt.Println(tunnel.AppName, tunnel.Version)
			return

		case "--tray":
			enabled, err := service.TrayEnabled()
			if err != nil || !enabled {
				_ = service.RemoveTrayTask()
				return
			}
			app.RunTray()
			return

		case "--service":
			_ = tunnel.EnsureDirs(paths)
			logger := tunnel.NewLogger(paths.Logs, nil)
			cfg := loadConfig(paths, logger)
			logger.Printf("Windows 服務模式啟動（%s %s）", tunnel.AppName, tunnel.Version)
			if err := service.Run(func(ctx context.Context, logf func(string, ...any)) error {
				return engine.New(cfg, paths, logf).Run(ctx)
			}, logger.Printf); err != nil {
				logger.Printf("Windows 服務執行失敗：%v", err)
				os.Exit(1)
			}
			return

		case "--install-service":
			_ = tunnel.EnsureDirs(paths)
			logger := tunnel.NewLogger(paths.Logs, nil)
			exe, err := executablePath()
			if err == nil {
				err = service.Install(exe)
			}
			if err != nil {
				logger.Printf("安裝 Windows 服務失敗：%v", err)
				os.Exit(1)
			}
			logger.Printf("Windows 服務已安裝並啟動：%s", exe)
			return

		case "--uninstall-service":
			logger := tunnel.NewLogger(paths.Logs, nil)
			if err := service.StopAndRemove(); err != nil {
				logger.Printf("移除 Windows 服務失敗：%v", err)
				os.Exit(1)
			}
			return

		case "--start-service":
			if err := service.Start(); err != nil {
				os.Exit(1)
			}
			return

		case "--stop-service":
			if err := service.Stop(); err != nil {
				os.Exit(1)
			}
			return

		case "--pair":
			attachConsole()
			runPairCLI(paths)
			return

		case "remote-control":
			// AI-facing CLI for the remote web control plugin. It never starts
			// the GUI or the engine; it talks to the running engine over
			// loopback using the token file written on startup.
			attachConsole()
			os.Exit(remotecontrol.RunCLI(os.Args[2:], paths))

		case "--run":
			_ = tunnel.EnsureDirs(paths)
			logger := tunnel.NewLogger(paths.Logs, nil)
			cfg := loadConfig(paths, logger)
			logger.Printf("前景引擎模式啟動（%s %s --run）", tunnel.AppName, tunnel.Version)
			if err := engine.New(cfg, paths, logger.Printf).Run(context.Background()); err != nil {
				logger.Printf("引擎執行失敗：%v", err)
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return

		case "--download-models":
			// Developer-only manual recovery tool. build.bat never calls
			// this path; missing or undersized model files fail the build
			// instead. Pass --force (or -f) to re-download even when the
			// six files already satisfy the minimum-size checks.
			attachConsole()
			force := len(os.Args) > 2 && (os.Args[2] == "--force" || os.Args[2] == "-f")
			_ = tunnel.EnsureDirs(paths)
			if err := downloadModels(paths, force); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
	}

	app.RunGUI()
}
