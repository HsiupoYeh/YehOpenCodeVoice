package remotecontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"yehopencodevoice/internal/tunnel"
)

const cliHelp = `YehOpenCodeVoice 遠端網頁控制（AI 專用指令）

用法：
  YehOpenCodeVoice.exe remote-control submit --space <Space ID 或名稱> --page <分頁標籤>
  YehOpenCodeVoice.exe remote-control reclaim
  YehOpenCodeVoice.exe remote-control check
  YehOpenCodeVoice.exe remote-control --help

指令：
  submit    交出指定的唯一分頁：切成 390×844 手機模擬、準備遠端畫面與操作。
            需要 YehOpenCodeVoice 正在執行，且已安裝並開啟 ego lite。
            Space 與分頁標籤就是 ego-browser 的 Space 與 Page（例如 p1、p2）。
  reclaim   收回分頁：停止遠端控制、清除待接管狀態，分頁恢復 AI 操作的桌面畫面。
            沒有待接管分頁時也會成功。
  check     檢查 ego lite（ego-browser）是否已安裝在預設安裝位置，並顯示版本。
            離開碼：0 已安裝；1 找不到。

使用需求：電腦必須已安裝 ego lite（內含 ego-browser），且只能安裝在預設安裝位置
（%USERPROFILE%\.local\share\ego\active_version_dir\ego-browser.exe 由官方安裝程式建立）；
不接受可攜版或其他自訂路徑。目前測試版本為 ego lite 0.6.6.32。

完整使用方式與注意事項請閱讀：C:\YehOpenCodeVoice\doc\AI-REMOTE-CONTROL.md
`

// RunCLI runs the `remote-control` subcommand and returns the process exit code.
func RunCLI(args []string, paths tunnel.Paths) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, _ = io.WriteString(os.Stdout, cliHelp)
		return 0
	}
	switch args[0] {
	case "submit":
		return runSubmit(args[1:], paths)
	case "reclaim":
		if len(args) > 1 && (args[1] == "--help" || args[1] == "-h") {
			_, _ = io.WriteString(os.Stdout, cliHelp)
			return 0
		}
		return runReclaim(args[1:], paths)
	case "check":
		if len(args) > 1 && (args[1] == "--help" || args[1] == "-h") {
			_, _ = io.WriteString(os.Stdout, cliHelp)
			return 0
		}
		return runCheck()
	default:
		fmt.Fprintf(os.Stderr, "remote-control: 未知的子指令 %q\n\n%s", args[0], cliHelp)
		return 2
	}
}

func dataDir(paths tunnel.Paths) string {
	return filepath.Join(paths.Root, "data", "remote-control")
}

func readEngineInfo(paths tunnel.Paths) (engineInfo, error) {
	var info engineInfo
	path := filepath.Join(dataDir(paths), "engine.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return info, errors.New("YehOpenCodeVoice 目前沒有在執行（找不到本機控制資訊）；請先啟動 YehOpenCodeVoice")
	}
	if err := json.Unmarshal(raw, &info); err != nil || strings.TrimSpace(info.URL) == "" || strings.TrimSpace(info.Token) == "" {
		return info, errors.New("本機控制資訊無法讀取；請確認 YehOpenCodeVoice 已正常啟動")
	}
	u, err := url.Parse(info.URL)
	if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" && u.Hostname() != "localhost") {
		return info, errors.New("本機控制資訊的位址不是 loopback，已拒絕使用")
	}
	return info, nil
}

type cliHTTPError struct {
	Status  int
	Message string
}

func (e *cliHTTPError) Error() string { return e.Message }

func callEngine(info engineInfo, method, path string, body any, timeout time.Duration) (map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, strings.TrimRight(info.URL, "/")+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("無法連線到執行中的 YehOpenCodeVoice；請確認它仍在執行")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode != http.StatusOK {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = fmt.Sprintf("YehOpenCodeVoice 回應 HTTP %d", resp.StatusCode)
		}
		return out, &cliHTTPError{Status: resp.StatusCode, Message: msg}
	}
	return out, nil
}

func runSubmit(args []string, paths tunnel.Paths) int {
	fs := flag.NewFlagSet("remote-control submit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	space := fs.String("space", "", "ego lite Space ID 或名稱")
	page := fs.String("page", "", "ego-browser 分頁標籤，例如 p1")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "remote-control submit: 參數錯誤：%v\n\n%s", err, cliHelp)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "remote-control submit: 多餘的參數 %q\n\n%s", strings.Join(fs.Args(), " "), cliHelp)
		return 2
	}
	*space = strings.TrimSpace(*space)
	*page = strings.TrimSpace(*page)
	if *space == "" || *page == "" {
		fmt.Fprintln(os.Stderr, "remote-control submit: 必須同時指定 --space 與 --page。")
		fmt.Fprintln(os.Stderr, "請先閱讀 C:\\YehOpenCodeVoice\\doc\\AI-REMOTE-CONTROL.md")
		return 2
	}

	info, err := readEngineInfo(paths)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote-control submit:", err)
		return 1
	}
	resp, err := callEngine(info, http.MethodPost, "/__voice/remote/cli/submit",
		submitRequest{Space: *space, Page: *page}, 15*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote-control submit:", err)
		return 1
	}
	scriptPath, _ := resp["bridgePath"].(string)
	if scriptPath == "" {
		_ = rollback(info)
		fmt.Fprintln(os.Stderr, "remote-control submit: YehOpenCodeVoice 未回傳橋接腳本路徑")
		return 1
	}
	ego, err := locateEgoBrowser()
	if err != nil {
		_ = rollback(info)
		fmt.Fprintln(os.Stderr, "remote-control submit:", err)
		return 1
	}
	if err := launchBridge(ego, scriptPath); err != nil {
		_ = rollback(info)
		fmt.Fprintln(os.Stderr, "remote-control submit: 無法啟動 ego-browser 橋接：", err)
		return 1
	}
	// When this CLI ran elevated it launched the bridge through explorer.exe
	// (medium integrity) so ego lite accepts it. If the bridge has not
	// connected after a few seconds, fall back to launching it directly.
	if isElevated() {
		connected := false
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if st, serr := callEngine(info, http.MethodGet, "/__voice/remote/cli/status", nil, 5*time.Second); serr == nil {
				if b, _ := st["bridge"].(bool); b {
					connected = true
					break
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !connected {
			_ = launchBridgeDirect(ego, scriptPath)
		}
	}
	msg, _ := resp["message"].(string)
	if msg == "" {
		msg = fmt.Sprintf("已提交 Space %s 的 %s 分頁。", *space, *page)
	}
	fmt.Println(msg)
	return 0
}

func rollback(info engineInfo) error {
	_, err := callEngine(info, http.MethodPost, "/__voice/remote/cli/reclaim", nil, 15*time.Second)
	return err
}

func runReclaim(args []string, paths tunnel.Paths) int {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, "remote-control reclaim: 不接受額外參數 %q\n", strings.Join(args, " "))
		return 2
	}
	info, err := readEngineInfo(paths)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote-control reclaim:", err)
		return 1
	}
	resp, err := callEngine(info, http.MethodPost, "/__voice/remote/cli/reclaim", nil, 20*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote-control reclaim:", err)
		return 1
	}
	msg, _ := resp["message"].(string)
	if msg == "" {
		msg = "已收回分頁。"
	}
	fmt.Println(msg)
	return 0
}

// locateEgoBrowser finds the ego-browser CLI. It runs in the AI's (normally
// non-elevated) process, not in the engine service, because ego lite rejects
// an ego-browser that runs as administrator.
//
// Only the default install location created by the official ego lite installer
// is accepted (~/.local/share/ego/active_version_dir/ego-browser.exe). Portable
// copies or custom install directories on PATH are deliberately ignored.
// YEHOPENCODEVOICE_EGO_BROWSER is a developer override for testing only.
func locateEgoBrowser() (string, error) {
	if v := strings.TrimSpace(os.Getenv("YEHOPENCODEVOICE_EGO_BROWSER")); v != "" {
		if st, err := os.Stat(v); err == nil && !st.IsDir() {
			return v, nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "share", "ego", "active_version_dir", "ego-browser.exe")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("找不到 ego-browser（請確認已安裝 ego lite 於預設安裝位置並完成首次設定；僅支援官方安裝程式安裝在預設路徑，不接受可攜版或其他自訂路徑）")
}

// egoLiteVersion reports the installed ego lite version when it can be
// determined from the default installation (lite_running_version file or the
// versioned directory behind active_version_dir). It returns "" if unknown.
func egoLiteVersion(egoPath string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(home, ".local", "share", "ego", "lite_running_version")); err == nil {
			v := strings.TrimSpace(string(raw))
			if v != "" {
				return filepath.Base(filepath.Clean(v))
			}
		}
	}
	resolved := egoPath
	if r, err := filepath.EvalSymlinks(egoPath); err == nil {
		resolved = r
	}
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Application") && parts[i+1] != "" {
			return parts[i+1]
		}
	}
	return ""
}

// egoLiteStatus reports whether ego lite is installed at the default install
// location and, when known, its version. It never fails; a missing install is
// reported as (false, "").
func egoLiteStatus() (bool, string) {
	p, err := locateEgoBrowser()
	if err != nil {
		return false, ""
	}
	return true, egoLiteVersion(p)
}

func runCheck() int {
	ego, err := locateEgoBrowser()
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote-control check:", err)
		fmt.Fprintln(os.Stderr, "尚未安裝 ego lite（或安裝位置不是預設路徑）。請先安裝官方 ego lite 至預設位置並完成首次設定。目前測試版本為 ego lite 0.6.6.32。")
		return 1
	}
	if v := egoLiteVersion(ego); v != "" {
		fmt.Printf("已安裝 ego lite %s：%s\n", v, ego)
	} else {
		fmt.Printf("已安裝 ego lite：%s（無法判斷版本；目前測試版本為 ego lite 0.6.6.32）\n", ego)
	}
	return 0
}

const (
	createBreakawayFromJob = 0x01000000
	detachedProcess        = 0x00000008
	createNewProcessGroup  = 0x00000200
)

func bridgeScriptArg(scriptPath string) string {
	u := &url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(scriptPath)}
	return "await import('" + u.String() + "')"
}

// launchBridge starts the bridge inside ego-browser. When this CLI runs
// elevated (the shipped EXE has requireAdministrator, and AI agents often run
// in the same elevated session), a direct child would also be elevated and ego
// lite rejects an administrator ego-browser. In that case the bridge is started
// through explorer.exe with a hidden WScript wrapper, which drops it to medium
// integrity. A non-elevated CLI simply starts it directly.
func launchBridge(egoPath, scriptPath string) error {
	if isElevated() {
		if err := launchBridgeViaExplorer(egoPath, scriptPath); err == nil {
			return nil
		}
	}
	return launchBridgeDirect(egoPath, scriptPath)
}

func launchBridgeViaExplorer(egoPath, scriptPath string) error {
	explorer, err := exec.LookPath("explorer.exe")
	if err != nil {
		explorer = filepath.Join(os.Getenv("WINDIR"), "explorer.exe")
		if _, serr := os.Stat(explorer); serr != nil {
			return serr
		}
	}
	script := bridgeScriptArg(scriptPath)
	cmdLine := `"` + egoPath + `" nodejs -e "` + script + `"`
	vbs := "Set sh = CreateObject(\"WScript.Shell\")\r\n" +
		"sh.Run \"" + strings.ReplaceAll(cmdLine, `"`, `""`) + "\", 0, False\r\n"
	vbsPath := filepath.Join(filepath.Dir(scriptPath), "run.vbs")
	if err := os.WriteFile(vbsPath, []byte(vbs), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(explorer, vbsPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

func launchBridgeDirect(egoPath, scriptPath string) error {
	script := bridgeScriptArg(scriptPath)
	start := func(flags uint32) error {
		cmd := exec.Command(egoPath, "nodejs", "-e", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: flags,
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		_ = cmd.Process.Release()
		return nil
	}
	// Break away from a kill-on-close job (some terminals and agents wrap
	// commands in one) so the bridge survives after this CLI exits. Fall back
	// to a normal detached process when the job does not allow breakaway.
	base := uint32(detachedProcess | createNewProcessGroup)
	if err := start(base | createBreakawayFromJob); err == nil {
		return nil
	}
	return start(base)
}

func isElevated() bool {
	tok := windows.GetCurrentProcessToken()
	return tok.IsElevated()
}

// keep unsafe referenced on older Go versions where SysProcAttr layout differs.
var _ = unsafe.Sizeof(0)
