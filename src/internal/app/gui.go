package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows/svc"

	"yehopencodevoice/internal/engine"
	"yehopencodevoice/internal/opencode"
	"yehopencodevoice/internal/service"
	"yehopencodevoice/internal/tunnel"
)

const (
	windowTitle = "YehOpenCodeVoice"
	appWidth    = 880
	appHeight   = 600
	maxLogLines = 2000
	// Win32 multiline edit controls default to a 30,000-character limit.
	// Keep enough room for maxLogLines so the log panel never freezes mid-line.
	maxLogChars = 2000000
)

// engineManager runs the gateway+tunnel engine inside the elevated GUI
// process when the Windows service is not enabled.
type engineManager struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	eng    *engine.Engine
}

// Status returns the foreground engine's snapshot, if one has been started.
func (m *engineManager) Status() (engine.Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.eng == nil {
		return engine.Status{}, false
	}
	return m.eng.Status(), true
}

func (m *engineManager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancel != nil
}

func (m *engineManager) Start(cfg tunnel.Config, paths tunnel.Paths, logf func(string, ...any)) error {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return errors.New("前景引擎已在執行中")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cancel = cancel
	m.done = done
	m.mu.Unlock()

	eng := engine.New(cfg, paths, logf)
	m.mu.Lock()
	m.eng = eng
	m.mu.Unlock()
	go func() {
		defer close(done)
		err := eng.Run(ctx)
		if err != nil {
			logf("YehOpenCodeVoice 引擎結束：%v", err)
		} else {
			logf("YehOpenCodeVoice 引擎已停止")
		}
		m.mu.Lock()
		if m.done == done {
			m.cancel = nil
			m.done = nil
		}
		m.mu.Unlock()
	}()
	return nil
}

func (m *engineManager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	done := m.done
	m.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

type gui struct {
	mw       *walk.MainWindow
	ni       *walk.NotifyIcon
	icon     *walk.Icon
	paths    tunnel.Paths
	cfg      tunnel.Config
	logger   *tunnel.Logger
	logf     func(string, ...any)
	engine   engineManager
	busy     atomic.Bool
	exiting  atomic.Bool
	stopPoll chan struct{}
	stopOnce sync.Once

	statusLabel        *walk.Label
	opencodeLabel      *walk.Label
	bundleLabel        *walk.Label
	urlEdit            *walk.LineEdit
	serviceStatusLabel *walk.Label
	routeLabel         *walk.Label
	logEdit            *walk.TextEdit
	startBtn           *walk.PushButton
	stopBtn            *walk.PushButton
	pairBtn            *walk.PushButton
	enableBtn          *walk.PushButton
	disableBtn         *walk.PushButton
	copyBtn            *walk.PushButton
	openBtn            *walk.PushButton

	currentURL string
	lastLog    string
	logDay     string
	logOffset  int64
	logLines   int

	recovery *recoveryTab

	instance *instanceServer
}

// RunGUI starts the elevated Win32 control panel and tray icon. It returns
// immediately if another GUI instance is already running.
func RunGUI() { runGUI(false) }

// RunTray starts the control panel hidden and shows only the tray icon.
func RunTray() { runGUI(true) }

func runGUI(startHidden bool) {
	// The named-pipe lock must be acquired before creating directories, the
	// logger or any window: a second launch only forwards its command to the
	// primary instance (or becomes primary itself if the old one just exited).
	srv, primary := acquireSingleInstance(startHidden)
	if !primary {
		return
	}
	defer srv.close()

	paths := tunnel.DefaultPaths()
	_ = tunnel.EnsureDirs(paths)

	logger := tunnel.NewLogger(paths.Logs, nil)
	// The log panel only shows lines written after this point: start at the
	// current end of today's file instead of loading existing history.
	now := time.Now()
	var logOffset int64
	if fi, err := os.Stat(tunnel.LogPathFor(paths.Logs, now)); err == nil {
		logOffset = fi.Size()
	}
	g := &gui{
		paths:     paths,
		logger:    logger,
		logf:      logger.Printf,
		stopPoll:  make(chan struct{}),
		instance:  srv,
		logDay:    now.Format("2006-01-02"),
		logOffset: logOffset,
	}
	cfg, cfgErr := tunnel.LoadConfig(paths)
	if cfgErr != nil {
		logger.Printf("讀取設定失敗，改用預設值：%v", cfgErr)
		cfg = tunnel.DefaultConfig()
	}
	if strings.TrimSpace(cfg.Gateway) == "" {
		cfg.Gateway = tunnel.DefaultGatewayAddr
	}
	cfg.Target = cfg.Gateway
	g.cfg = cfg

	if err := g.build(); err != nil {
		logger.Printf("建立主視窗失敗：%v", err)
		if g.mw != nil {
			walk.MsgBox(g.mw, windowTitle, "建立主視窗失敗：\n"+err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
		}
		return
	}
	if cfgErr != nil {
		walk.MsgBox(g.mw, windowTitle, "讀取設定檔失敗，已使用預設值：\n"+cfgErr.Error(), walk.MsgBoxOK|walk.MsgBoxIconWarning)
	}

	srv.onCommand(func(cmd instanceCommand) {
		if cmd.Cmd != "show" {
			return
		}
		if g.mw == nil || g.mw.IsDisposed() || g.exiting.Load() {
			return
		}
		g.mw.Synchronize(func() {
			if !g.exiting.Load() {
				g.showWindow()
			}
		})
	})

	if !startHidden {
		g.showWindow()
	}
	g.setupTray()
	g.refreshUI()
	go g.pollLoop()
	g.mw.Run()
}

func loadAppIcon(logf func(string, ...any)) *walk.Icon {
	for id := 1; id <= 8; id++ {
		if icon, err := walk.NewIconFromResourceId(id); err == nil {
			return icon
		}
	}
	if exe, err := os.Executable(); err == nil {
		if abs, e := filepath.Abs(exe); e == nil {
			exe = abs
		}
		if icon, err := walk.NewIconExtractedFromFile(exe, 0, 0); err == nil {
			return icon
		}
	}
	if logf != nil {
		logf("載入程式圖示資源失敗，改用系統預設圖示")
	}
	return walk.IconApplication()
}

// newEllipsisLabel creates a single-line label that shrinks with the layout
// instead of contributing its full text width to the window's minimum width.
// Without an ellipsis mode, a long transient status/error string makes Walk
// grow the whole window and never shrink it back.
func newEllipsisLabel(parent walk.Container) (*walk.Label, error) {
	l, err := walk.NewLabel(parent)
	if err != nil {
		return nil, err
	}
	if err := l.SetEllipsisMode(walk.EllipsisEnd); err != nil {
		return nil, err
	}
	return l, nil
}

// setLabelText keeps the full text available as a tooltip while the visible
// label is allowed to elide at its allocated width.
func setLabelText(label *walk.Label, text string) {
	_ = label.SetToolTipText(text)
	_ = label.SetText(text)
}

func (g *gui) build() error {
	mw, err := walk.NewMainWindow()
	if err != nil {
		return err
	}
	g.mw = mw
	_ = mw.SetTitle(windowTitle + " " + tunnel.Version)
	mw.SetSize(walk.Size{Width: appWidth, Height: appHeight})

	icon := loadAppIcon(g.logf)
	g.icon = icon
	if err := mw.SetIcon(icon); err != nil {
		g.logf("設定主視窗圖示失敗：%v", err)
	}

	helpMenu, err := walk.NewMenu()
	if err != nil {
		return err
	}
	aboutAction := walk.NewAction()
	_ = aboutAction.SetText("關於我(&A)")
	aboutAction.Triggered().Attach(g.showAbout)
	_ = helpMenu.Actions().Add(aboutAction)
	helpAction := walk.NewMenuAction(helpMenu)
	_ = helpAction.SetText("說明(&H)")
	_ = mw.Menu().Actions().Add(helpAction)

	rootLayout := walk.NewVBoxLayout()
	_ = rootLayout.SetMargins(walk.Margins{HNear: 8, VNear: 8, HFar: 8, VFar: 8})
	_ = rootLayout.SetSpacing(6)
	_ = mw.SetLayout(rootLayout)

	tabs, err := walk.NewTabWidget(mw)
	if err != nil {
		return err
	}
	mainPage, err := walk.NewTabPage()
	if err != nil {
		return err
	}
	_ = mainPage.SetTitle("主程式")
	mainLayout := walk.NewVBoxLayout()
	_ = mainLayout.SetMargins(walk.Margins{HNear: 10, VNear: 10, HFar: 10, VFar: 10})
	_ = mainLayout.SetSpacing(10)
	_ = mainPage.SetLayout(mainLayout)

	// --- Gateway + OpenTunnel group ---
	clientGroup, err := walk.NewGroupBox(mainPage)
	if err != nil {
		return err
	}
	_ = clientGroup.SetTitle("OpenCode 語音閘道（OpenTunnel）")
	clientLayout := walk.NewVBoxLayout()
	_ = clientLayout.SetMargins(walk.Margins{HNear: 10, VNear: 8, HFar: 10, VFar: 8})
	_ = clientLayout.SetSpacing(6)
	_ = clientGroup.SetLayout(clientLayout)

	statusRow, err := walk.NewComposite(clientGroup)
	if err != nil {
		return err
	}
	statusRowLayout := walk.NewHBoxLayout()
	_ = statusRowLayout.SetMargins(walk.Margins{})
	_ = statusRowLayout.SetSpacing(6)
	_ = statusRow.SetLayout(statusRowLayout)
	if _, err := newFocusSink(statusRow); err != nil {
		return err
	}
	if l, e := walk.NewLabel(statusRow); e == nil {
		_ = l.SetText("狀態：")
	}
	g.statusLabel, err = newEllipsisLabel(statusRow)
	if err != nil {
		return err
	}
	setLabelText(g.statusLabel, "已停止")

	g.opencodeLabel, err = newEllipsisLabel(clientGroup)
	if err != nil {
		return err
	}
	setLabelText(g.opencodeLabel, "OpenCode：尚未連線")

	urlRow, err := walk.NewComposite(clientGroup)
	if err != nil {
		return err
	}
	urlRowLayout := walk.NewHBoxLayout()
	_ = urlRowLayout.SetMargins(walk.Margins{})
	_ = urlRowLayout.SetSpacing(6)
	_ = urlRow.SetLayout(urlRowLayout)
	if l, e := walk.NewLabel(urlRow); e == nil {
		_ = l.SetText("公開 URL：")
	}
	g.urlEdit, err = walk.NewLineEdit(urlRow)
	if err != nil {
		return err
	}
	_ = g.urlEdit.SetReadOnly(true)
	_ = urlRowLayout.SetStretchFactor(g.urlEdit, 1)
	g.copyBtn, err = walk.NewPushButton(urlRow)
	if err != nil {
		return err
	}
	_ = g.copyBtn.SetText("複製")
	g.copyBtn.Clicked().Attach(func() { g.onCopyURL() })
	g.openBtn, err = walk.NewPushButton(urlRow)
	if err != nil {
		return err
	}
	_ = g.openBtn.SetText("開啟")
	g.openBtn.Clicked().Attach(func() { g.onOpenURL() })

	g.routeLabel, err = newEllipsisLabel(clientGroup)
	if err != nil {
		return err
	}
	setLabelText(g.routeLabel, g.routeLine())

	g.bundleLabel, err = newEllipsisLabel(clientGroup)
	if err != nil {
		return err
	}
	setLabelText(g.bundleLabel, "語音模型：檢查中…")

	actionRow, err := walk.NewComposite(clientGroup)
	if err != nil {
		return err
	}
	actionLayout := walk.NewHBoxLayout()
	_ = actionLayout.SetMargins(walk.Margins{})
	_ = actionLayout.SetSpacing(8)
	_ = actionRow.SetLayout(actionLayout)
	g.startBtn, err = walk.NewPushButton(actionRow)
	if err != nil {
		return err
	}
	_ = g.startBtn.SetText("啟動")
	g.startBtn.Clicked().Attach(func() { g.onStart() })
	g.stopBtn, err = walk.NewPushButton(actionRow)
	if err != nil {
		return err
	}
	_ = g.stopBtn.SetText("停止")
	g.stopBtn.Clicked().Attach(func() { g.onStop() })
	g.pairBtn, err = walk.NewPushButton(actionRow)
	if err != nil {
		return err
	}
	_ = g.pairBtn.SetText("配對手機")
	g.pairBtn.Clicked().Attach(func() { g.onPairPhone() })
	hideBtn, err := walk.NewPushButton(actionRow)
	if err != nil {
		return err
	}
	_ = hideBtn.SetText("縮到 Tray")
	hideBtn.Clicked().Attach(func() { g.mw.Hide() })

	// --- Windows service group ---
	serviceGroup, err := walk.NewGroupBox(mainPage)
	if err != nil {
		return err
	}
	_ = serviceGroup.SetTitle("Windows 服務")
	serviceLayout := walk.NewVBoxLayout()
	_ = serviceLayout.SetMargins(walk.Margins{HNear: 10, VNear: 8, HFar: 10, VFar: 8})
	_ = serviceLayout.SetSpacing(6)
	_ = serviceGroup.SetLayout(serviceLayout)

	g.serviceStatusLabel, err = newEllipsisLabel(serviceGroup)
	if err != nil {
		return err
	}
	setLabelText(g.serviceStatusLabel, "Windows 服務：尚未啟用")
	serviceNote, err := newEllipsisLabel(serviceGroup)
	if err != nil {
		return err
	}
	setLabelText(serviceNote, "啟用後會註冊為自動啟動的 Windows 服務（LocalSystem）；關閉此控制台後仍會持續提供通道，下次登入會自動顯示 Tray。")

	serviceButtons, err := walk.NewComposite(serviceGroup)
	if err != nil {
		return err
	}
	serviceButtonsLayout := walk.NewHBoxLayout()
	_ = serviceButtonsLayout.SetMargins(walk.Margins{})
	_ = serviceButtonsLayout.SetSpacing(8)
	_ = serviceButtons.SetLayout(serviceButtonsLayout)
	g.enableBtn, err = walk.NewPushButton(serviceButtons)
	if err != nil {
		return err
	}
	_ = g.enableBtn.SetText("啟用服務")
	g.enableBtn.Clicked().Attach(func() { g.onEnableService() })
	g.disableBtn, err = walk.NewPushButton(serviceButtons)
	if err != nil {
		return err
	}
	_ = g.disableBtn.SetText("停用服務")
	g.disableBtn.Clicked().Attach(func() { g.onDisableService() })

	// --- Log group ---
	logGroup, err := walk.NewGroupBox(mainPage)
	if err != nil {
		return err
	}
	_ = logGroup.SetTitle("日誌")
	logLayout := walk.NewVBoxLayout()
	_ = logLayout.SetMargins(walk.Margins{HNear: 10, VNear: 8, HFar: 10, VFar: 8})
	_ = logGroup.SetLayout(logLayout)
	logHeader, err := walk.NewComposite(logGroup)
	if err != nil {
		return err
	}
	logHeaderLayout := walk.NewHBoxLayout()
	_ = logHeaderLayout.SetMargins(walk.Margins{})
	_ = logHeaderLayout.SetSpacing(6)
	_ = logHeader.SetLayout(logHeaderLayout)
	logNote, err := newEllipsisLabel(logHeader)
	if err != nil {
		return err
	}
	setLabelText(logNote, "只顯示開啟後的新訊息（最多 2000 行）")
	_ = logHeaderLayout.SetStretchFactor(logNote, 1)
	openLogsBtn, err := walk.NewPushButton(logHeader)
	if err != nil {
		return err
	}
	_ = openLogsBtn.SetText("開啟日誌資料夾")
	openLogsBtn.Clicked().Attach(func() { g.onOpenLogsDir() })
	g.logEdit, err = walk.NewTextEditWithStyle(logGroup, win.WS_VSCROLL|win.ES_AUTOVSCROLL)
	if err != nil {
		return err
	}
	_ = g.logEdit.SetReadOnly(true)
	g.logEdit.SetMaxLength(maxLogChars)
	_ = logLayout.SetStretchFactor(g.logEdit, 1)

	_ = mainLayout.SetStretchFactor(logGroup, 1)

	historyPage, err := walk.NewTabPage()
	if err != nil {
		return err
	}
	_ = historyPage.SetTitle("更新紀錄")
	historyLayout := walk.NewVBoxLayout()
	_ = historyLayout.SetMargins(walk.Margins{HNear: 10, VNear: 10, HFar: 10, VFar: 10})
	_ = historyPage.SetLayout(historyLayout)
	if _, err := newFocusSink(historyPage); err != nil {
		return err
	}
	historyEdit, err := walk.NewTextEditWithStyle(historyPage, win.WS_VSCROLL|win.ES_AUTOVSCROLL)
	if err != nil {
		return err
	}
	_ = historyEdit.SetReadOnly(true)
	historyEdit.SetMaxLength(maxLogChars)
	_ = historyEdit.SetText("YehOpenCodeVoice 更新紀錄\r\n\r\n" +
		"v20270101a\r\n" +
		"- 遠端網頁控制：新增 `internal/remotecontrol` 與 `/__voice/remote/*`（狀態、一次性票證、WebSocket 畫面串流與輸入、AI 用本機 CLI 端點）。AI 以 `YehOpenCodeVoice.exe remote-control submit --space <Space> --page <p1>` 提交單一 ego lite 分頁、以 `remote-control reclaim` 收回；說明文件 `doc\\AI-REMOTE-CONTROL.md` 隨安裝程式安裝到 `C:\\YehOpenCodeVoice\\doc\\`。\r\n" +
		"- 語音設定面板新增「遠端網頁控制」區塊：「遠端控制提示詞」按鈕把標準提示詞填入 OpenCode 提示詞框（不自動送出，按鈕本身不消耗 Token；自行送出後由 AI 處理才依模型計費）；「重新調整畫面」按鈕在 AI 提交分頁就緒後才可按，免經過 AI、不花 Token 直接收回舊橋接、重新提交同一 Space／分頁並重新啟動橋接（重置時遠端畫面自動關閉，完成後提示再按「開始遠端控制」；分頁已不存在時顯示錯誤）；「開始遠端控制」按鈕在 AI 提交分頁就緒前為灰色，就緒後才可按（不呼叫 AI、不消耗 Token），且語音聆聽中不可按。三個按鈕可按時分別以青（遠端控制提示詞）、琥珀（重新調整畫面）、藍（開始遠端控制）色調區分角色，不能按時一律同一個灰色。遠端控制提示詞的標準提示詞與使用文件（HOWTO、README、AI-REMOTE-CONTROL.md）都明載使用需求：必須先安裝 ego lite（ego-browser），且只支援官方安裝程式的預設安裝位置、不接受可攜版或其他自訂路徑，目前已測試版本為 ego lite 0.6.6.32。新增 `remote-control check` 子指令：不需提交分頁即可檢查 ego lite 是否已安裝於預設位置並顯示版本（離開碼 0 已安裝、1 找不到）；`locateEgoBrowser` 改為只認預設安裝位置（不再採用 PATH 上的 ego-browser，避免可攜版被誤用），`YEHOPENCODEVOICE_EGO_BROWSER` 僅保留為開發測試覆寫。`/__voice/remote/status` 新增 `egoInstalled`／`egoVersion`：未安裝 ego lite（或不在預設位置）時只有遠端功能停用，面板「遠端網頁控制」區塊顯示紅色警示「未偵測到 ego lite（ego-browser）…」並將三個遠端按鈕一律灰色停用，引擎啟動只記一筆狀態日誌，語音與推播等其他功能不受影響；安裝後重新整理頁面即恢復。文件並加入 ego lite 來源與授權提醒：由 Citro Labs Pte. Limited 提供（官網 https://lite.ego.app、GitHub citrolabs/ego-lite），本工具未隨附或散布、與其無關聯或背書；GitHub 倉庫為 MIT、桌面瀏覽器本體適用 Citro Labs 服務條款（目前免費、設計為個人與非商業用途、可能變動），是否可商用由 Citro Labs 決定，本工具僅提醒不保證。\r\n" +
		"- 遠端畫面：全螢幕不透明覆蓋圖層、上方精簡工具列（頁目標題、連線狀態、完成）與手機感外框；自訂瀏覽器控制列提供「上一頁」「下一頁」「重新整理」按鈕與可編輯網址列（顯示目前頁面網址，輸入網址按 Enter 前往，自動補上 https://、localhost／127.0.0.1 補 http://，拒絕 javascript:／data:／file: 等危險 scheme；上一頁／下一頁依瀏覽歷史位置自動啟用或停用；網址只傳給已配對的檢視器、不寫入日誌）。固定 390×844 直向手機模擬畫面以 CSS transform 縮放，座標換算回 0～390／0～844。JPEG 390×844、DPR 1、品質 55、最高 8 fps，只在頁面變動且使用者檢視時才送、只留最新畫面不排隊。\r\n" +
		"- 遠端畫面鍵盤感知排版：以 `window.visualViewport` 的 height／offsetTop 為準（同時監聽 visualViewport resize／scroll、隱藏輸入框 focus／focusout 與螢幕旋轉，並在鍵盤動畫後延遲重算）；軟鍵盤開啟時覆蓋圖層貼合可視區域，整支手機外框以原本的 `transform: scale(k)` 自動縮小到鍵盤上方（維持 0.25～1.5 倍），不會只上移而裁掉內容；隱藏輸入框固定在可視區域內，避免瀏覽器自動捲走覆蓋層；鍵盤關閉後恢復原狀。\r\n" +
		"- 手機模擬（390×844、mobile、DPR 1、觸控、行動版 UA）只在 AI 提交至收回期間套用；AI 操作期間維持桌面版，收回時清除模擬、還原 UA 並重新載入。語音聆聽與遠端接管互斥：進入遠端畫面即停止聆聽、關閉麥克風並隱藏語音 UI，關閉後恢復。\r\n" +
		"- 一次只允許一個待接管分頁；再次提交取代上一個；分頁關閉、Space 結束、橋接中斷、準備逾時或引擎停止會自動清除。遠端畫面、網址與輸入不寫入日誌或存檔，日誌只記狀態變化。\r\n" +
		"- 元件版本：主程式、NSIS 安裝程式 v20270101a；Voice 模組 v20270101a（新增 remote.js 與面板遠端控制區塊）；OpenTunnel 模組 v20261227a（未修改，沿用）；Service Worker Shell v20270101a1（新增 remote.js）；Sherpa 模型快取 v1；sherpa-onnx v2.0.4；opencc-js v1.4.2。\r\n" +
		"\r\n" +
		"v20261230a\r\n" +
		"- 日誌：改為按日分檔 `logs\\voice-YYYY-MM-DD.log`，每次寫入檢查並刪除超過 7 天（含今天共保留 7 天）的日期檔。控制台日誌面板不再載入舊紀錄，只顯示開啟後的新訊息（最多 2,000 行）並修正 30,000 字元上限造成的截斷；新增「開啟日誌資料夾」按鈕，完整歷史請自行開啟檔案查看。\r\n" +
		"- OpenCode 2.7.0：已實測通過（沿用 2.6.7 Rune 介面相容處理）。\r\n" +
		"- 靜態資產快取：OpenCode 2.6.x／2.7.0 前端帶版本參數（`?v=`）的 JS／WASM 與 `snippets/` 模組，經本機閘道改寫為 `Cache-Control: public, max-age=31536000, immutable`，重開頁面不必再逐一 revalidate 穿過 OpenTunnel；未帶版本參數的字型、manifest、圖示與 API 維持原本 no-cache、不寫入快取。\r\n" +
		"- 控制台版面：狀態、OpenCode、語音模型、Route、Windows 服務、驗證碼分頁與配對視窗的動態單行 Label 改為可省略（Ellipsis）並以 Tooltip 顯示全文，避免長訊息把視窗最小寬度撐大且無法縮回；切換分頁時不再自動全選文字框內容。\r\n" +
		"- 結束流程：修正 Tray 右鍵「結束」後行程仍留在工作管理員的問題；關閉單一實例具名管道前先取消阻塞中的連線，避免視窗與引擎都已停止後行程卡在管道關閉。\r\n" +
		"- 元件版本：主程式、NSIS 安裝程式 v20261230a；Voice 模組 v20261227b（沿用）；OpenTunnel 模組 v20261227a（未修改，沿用）；Service Worker Shell v20261227a1（沿用）；Sherpa 模型快取 v1；sherpa-onnx v2.0.4；opencc-js v1.4.2。\r\n" +
		"\r\n" +
		"v20261227b\r\n" +
		"- OpenCode 2.6.7（Rune）相容：HTML 路由強制 identity 編碼以確保注入，其他靜態資產／API 保留壓縮；配對驗證同時接受 Cookie 與 Authorization。\r\n" +
		"- 語音前端：新增 OpenCode 2.6.7 Rune 提示詞框（canvas／a11y DOM）定位與聚焦，沿用既有插入、選取、歷史與送出邏輯；沒有 Rune 介面時沿用 2.4.2 選擇器路徑。\r\n" +
		"- 推送與復原 API：配對後附帶 OpenCode 儲存憑證，避免 401。\r\n" +
		"- 元件版本：主程式、Voice、NSIS 安裝程式 v20261227b；OpenTunnel 模組 v20261227a（未修改，沿用）；Service Worker Shell v20261227a1（未修改，沿用）；Sherpa 模型快取 v1；sherpa-onnx v2.0.4；opencc-js v1.4.2。\r\n" +
		"\r\n" +
		"v20261227a\r\n" +
		"- 語音輸入：瀏覽器端內建 SenseVoice int8 + Silero VAD（WASM／Web Worker），邊講邊顯示、停頓自動定稿並插入提示詞框；音訊不上傳。\r\n" +
		"- 中文輸出：內嵌 opencc-js 即時簡轉繁（預設台灣用語），可切換台灣字形／香港／不轉換。\r\n" +
		"- 模型快取：下載與匯入皆以官方大小＋SHA-256 驗證，存入 Cache Storage；支援單一 .zip 匯出／匯入。\r\n" +
		"- 配對與公開通道：沿用 OpenCode 原生配對 API，經 OpenTunnel（route：yeh-voice）產生一次性 QR／連結。\r\n" +
		"- 本機閘道：反向代理 OpenCode（gzip／SSE／WebSocket），注入 voice.js（內容指紋／ETag 自動更新前端快取），只監聽 127.0.0.1，不需開放防火牆。\r\n" +
		"- 完成通知：標準 Web Push（VAPID＋aes128gcm），任務完成、失敗、提問／權限詢問通知；具推播額度與前景略過；支援 PWA 加主畫面。\r\n" +
		"- 遺失配對復原：廣告圖＋滑桿驗證後才可寄 6 位數驗證碼，主機全域 60 秒冷卻，透過私人 Discord 頻道收取，設定存於 recovery.json。\r\n" +
		"- Windows 整合：單一 EXE 同時提供 GUI／Tray／Windows 服務，具單一實例與高 DPI 版面；NSIS 安裝程式含模型、廣告圖與完整授權文件。\r\n" +
		"- 元件版本：主程式、OpenTunnel、Voice、NSIS 安裝程式 v20261227a；Service Worker Shell v20261227a1；Sherpa 模型快取 v1；sherpa-onnx v2.0.4；opencc-js v1.4.2。\r\n")
	_ = historyLayout.SetStretchFactor(historyEdit, 1)

	recoveryPage, err := g.newRecoveryTab()
	if err != nil {
		return err
	}
	g.recovery = recoveryPage

	if err := tabs.Pages().Add(mainPage); err != nil {
		return err
	}
	if err := tabs.Pages().Add(g.recovery.page); err != nil {
		return err
	}
	if err := tabs.Pages().Add(historyPage); err != nil {
		return err
	}
	tabs.CurrentIndexChanged().Attach(func() {
		if g.recovery == nil || tabs.CurrentIndex() < 0 {
			return
		}
		// 分頁開啟時讀取實際設定檔與廣告圖；若沒有未儲存變更，一併更新欄位。
		if !g.recovery.dirty() {
			g.recovery.loadIntoFields()
		} else {
			g.recovery.refreshStatus()
			g.recovery.refreshAds()
		}
	})
	_ = tabs.SetCurrentIndex(0)
	_ = rootLayout.SetStretchFactor(tabs, 1)

	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if g.exiting.Load() {
			return
		}
		*canceled = true
		mw.Hide()
	})
	screenW := int(win.GetSystemMetricsForDpi(win.SM_CXSCREEN, uint32(mw.DPI())))
	screenH := int(win.GetSystemMetricsForDpi(win.SM_CYSCREEN, uint32(mw.DPI())))
	pxW, pxH := mw.IntFrom96DPI(appWidth), mw.IntFrom96DPI(appHeight)
	mw.SetX(mw.IntTo96DPI((screenW - pxW) / 2))
	mw.SetY(mw.IntTo96DPI((screenH - pxH) / 2))
	return nil
}

func (g *gui) setupTray() {
	ni, err := walk.NewNotifyIcon(g.mw)
	if err != nil {
		g.logf("建立 Tray 圖示失敗：%v", err)
		return
	}
	g.ni = ni
	if err := ni.SetIcon(g.icon); err != nil {
		g.logf("設定 Tray 圖示失敗：%v", err)
	}
	_ = ni.SetToolTip(windowTitle + " " + tunnel.Version)

	menu := ni.ContextMenu()
	addAction := func(text string, fn func()) {
		action := walk.NewAction()
		_ = action.SetText(text)
		action.Triggered().Attach(fn)
		_ = menu.Actions().Add(action)
	}
	addAction("開啟控制台", g.showWindow)
	addAction("配對手機", g.onPairPhone)
	_ = menu.Actions().Add(walk.NewSeparatorAction())
	addAction("啟動", g.onStart)
	addAction("停止", g.onStop)
	_ = menu.Actions().Add(walk.NewSeparatorAction())
	addAction("結束", g.onExit)
	ni.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			g.showWindow()
		}
	})
	ni.MessageClicked().Attach(func() {
		g.showWindow()
	})
	if err := ni.SetVisible(true); err != nil {
		g.logf("顯示 Tray 圖示失敗：%v", err)
	}
}

func (g *gui) showWindow() {
	if g.mw == nil || g.mw.IsDisposed() || g.exiting.Load() {
		return
	}
	hwnd := g.mw.Handle()
	g.mw.Show()
	if win.IsIconic(hwnd) {
		win.ShowWindow(hwnd, win.SW_RESTORE)
	} else {
		win.ShowWindow(hwnd, win.SW_SHOW)
	}
	// If the modal pairing dialog is open, bring that popup to the foreground
	// instead of only its disabled owner.
	target := getLastActivePopup(hwnd)
	if target == 0 || !isWindow(target) {
		target = hwnd
	}
	if target != hwnd {
		if win.IsIconic(target) {
			win.ShowWindow(target, win.SW_RESTORE)
		} else {
			win.ShowWindow(target, win.SW_SHOW)
		}
	}
	bringToForeground(target)
	if target == hwnd {
		_ = g.mw.Activate()
	}
}

// opencodeRouteStatus returns "OpenCode <host:port>" when the OpenCode shared
// background service is discoverable and listening, or
// "OpenCode（未連線）" otherwise. Only the host:port is shown, never a URL with
// credentials or a path.
func (g *gui) opencodeRouteStatus() string {
	svc, err := opencode.Discover(g.cfg.OpenCodeServiceFile)
	if err != nil {
		return "OpenCode（未連線）"
	}
	raw := strings.TrimSpace(svc.URL)
	if v := strings.TrimSpace(g.cfg.OpenCodeURL); v != "" {
		raw = v
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "OpenCode（未連線）"
	}
	conn, err := net.DialTimeout("tcp", u.Host, 150*time.Millisecond)
	if err != nil {
		return "OpenCode（未連線）"
	}
	_ = conn.Close()
	return "OpenCode " + u.Host
}

// routeLine is the single-line route chain shown on the control panel. It is
// refreshed on every UI tick so an OpenCode restart (new port) or disconnect
// updates the label.
func (g *gui) routeLine() string {
	return fmt.Sprintf("Route：%s（公開URL如上方）→ 本機閘道 %s → %s", g.cfg.Route, g.cfg.Gateway, g.opencodeRouteStatus())
}

func (g *gui) showAbout() {
	text := fmt.Sprintf("%s\r\n版本：%s\r\n作者：HsiupoYeh", tunnel.AppName, tunnel.Version)
	walk.MsgBox(g.mw, "關於我", text, walk.MsgBoxOK|walk.MsgBoxIconInformation)
}

func (g *gui) runOp(fn func()) {
	if !g.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer func() {
			g.busy.Store(false)
			if !g.exiting.Load() {
				g.mw.Synchronize(g.refreshUI)
			}
		}()
		fn()
	}()
}

func (g *gui) onStart() {
	g.runOp(func() {
		installed, _, err := service.Status()
		if err != nil {
			g.logf("無法查詢服務狀態：%v", err)
			return
		}
		if installed {
			g.logf("正在啟動 Windows 服務 %s…", service.Name)
			if err := service.Start(); err != nil {
				g.logf("啟動 Windows 服務失敗：%v", err)
			} else {
				g.logf("Windows 服務已啟動")
			}
			return
		}
		g.logf("Windows 服務尚未啟用，改以控制台前景模式啟動引擎…")
		if err := g.engine.Start(g.cfg, g.paths, g.logf); err != nil {
			g.logf("啟動失敗：%v", err)
		}
	})
}

func (g *gui) onStop() {
	g.runOp(func() {
		installed, _, err := service.Status()
		if err != nil {
			g.logf("無法查詢服務狀態：%v", err)
			return
		}
		if installed {
			g.logf("正在停止 Windows 服務 %s…", service.Name)
			if err := service.Stop(); err != nil {
				g.logf("停止 Windows 服務失敗：%v", err)
			} else {
				g.logf("Windows 服務已停止")
			}
			return
		}
		if g.engine.Running() {
			g.logf("正在停止前景引擎…")
			g.engine.Stop()
		} else {
			g.logf("目前沒有執行中的 YehOpenCodeVoice 引擎")
		}
	})
}

func (g *gui) onEnableService() {
	g.runOp(func() {
		if g.engine.Running() {
			g.logf("先停止前景引擎，再交由 Windows 服務執行…")
			g.engine.Stop()
		}
		exe, err := os.Executable()
		if err != nil {
			g.logf("取得執行檔路徑失敗：%v", err)
			return
		}
		if exe, err = filepath.Abs(exe); err != nil {
			g.logf("解析執行檔路徑失敗：%v", err)
			return
		}
		g.logf("正在啟用 Windows 服務 %s（%s --service）…", service.Name, exe)
		if err := service.Install(exe); err != nil {
			g.logf("啟用服務失敗：%v", err)
			return
		}
		g.logf("Windows 服務已啟用並設為自動啟動，下次登入會自動顯示 Tray")
	})
}

func (g *gui) onDisableService() {
	g.runOp(func() {
		g.logf("正在停用並移除 Windows 服務 %s…", service.Name)
		if err := service.StopAndRemove(); err != nil {
			g.logf("停用服務失敗：%v", err)
			return
		}
		g.logf("Windows 服務已停用，登入 Tray 設定已移除（本機身分、設定與日誌保留）")
	})
}

func (g *gui) onPairPhone() {
	if g.currentURL == "" {
		walk.MsgBox(g.mw, windowTitle, "目前沒有公開 URL，請先啟動服務並確認 OpenTunnel 已連線。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}
	showPairDialog(g.mw, g.icon, g.cfg, g.paths, g.logf)
}

func (g *gui) onCopyURL() {
	if g.currentURL == "" {
		walk.MsgBox(g.mw, windowTitle, "目前沒有公開 URL，請先啟動服務。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}
	if err := walk.Clipboard().SetText(g.currentURL); err != nil {
		g.logf("複製 URL 失敗：%v", err)
	}
}

func (g *gui) onOpenURL() {
	if g.currentURL == "" {
		walk.MsgBox(g.mw, windowTitle, "目前沒有公開 URL，請先啟動服務。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", g.currentURL).Start(); err != nil {
		g.logf("開啟瀏覽器失敗：%v", err)
	}
}

func (g *gui) onOpenLogsDir() {
	if err := os.MkdirAll(g.paths.Logs, 0o700); err != nil {
		walk.MsgBox(g.mw, windowTitle, "無法建立日誌資料夾：\n"+err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	if err := exec.Command("explorer.exe", g.paths.Logs).Start(); err != nil {
		walk.MsgBox(g.mw, windowTitle, "開啟日誌資料夾失敗：\n"+err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
	}
}

func (g *gui) onExit() {
	if !g.exiting.CompareAndSwap(false, true) {
		return
	}
	g.stopOnce.Do(func() { close(g.stopPoll) })
	g.engine.Stop()
	if g.ni != nil {
		_ = g.ni.SetVisible(false)
		g.ni.Dispose()
	}
	if g.mw != nil {
		_ = g.mw.Close()
	}
}

func (g *gui) pollLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-g.stopPoll:
			return
		case <-ticker.C:
			if g.exiting.Load() {
				return
			}
			g.mw.Synchronize(func() {
				if !g.exiting.Load() {
					g.refreshUI()
				}
			})
		}
	}
}

func (g *gui) refreshUI() {
	if g.mw == nil || g.mw.IsDisposed() {
		return
	}
	installed, svcState, statusErr := service.Status()
	manualRunning := g.engine.Running()
	busy := g.busy.Load()

	statusText := "已停止"
	serviceText := "Windows 服務：尚未啟用（按「啟用服務」改由 Windows 服務管理）"
	switch {
	case statusErr != nil:
		statusText = "無法查詢 Windows 服務狀態"
		serviceText = fmt.Sprintf("Windows 服務：查詢失敗（%v）", statusErr)
	case installed:
		switch svcState {
		case svc.Running:
			statusText = "執行中（Windows 服務）"
			serviceText = "Windows 服務：已啟用，自動啟動（執行中）"
		case svc.StartPending:
			statusText = "服務啟動中…"
			serviceText = "Windows 服務：已啟用，自動啟動（啟動中）"
		case svc.StopPending:
			statusText = "服務停止中…"
			serviceText = "Windows 服務：已啟用，自動啟動（停止中）"
		case svc.Stopped:
			statusText = "已停止（Windows 服務已啟用）"
			serviceText = "Windows 服務：已啟用，自動啟動（已停止）"
		default:
			statusText = fmt.Sprintf("Windows 服務狀態：%d", svcState)
			serviceText = fmt.Sprintf("Windows 服務：已啟用（狀態 %d）", svcState)
		}
	case manualRunning:
		statusText = "執行中（前景模式，未啟用 Windows 服務）"
	}
	if busy {
		statusText += "［處理中…］"
	}
	setLabelText(g.statusLabel, statusText)
	setLabelText(g.serviceStatusLabel, serviceText)

	// OpenCode status line.
	opencodeText := "OpenCode：尚未連線（請先開啟 OpenCode 桌面版，再按「啟動」）"
	if g.cfg.OpenCodeURL != "" {
		opencodeText = fmt.Sprintf("OpenCode：%s（設定值）", g.cfg.OpenCodeURL)
	}
	if manualRunning {
		st := g.engineStatusSnapshot()
		if st.OpenCodeURL != "" {
			opencodeText = fmt.Sprintf("OpenCode：%s（版本 %s）", st.OpenCodeURL, st.OpenCodeVersion)
		}
		if st.LastError != nil {
			opencodeText = "OpenCode：" + st.LastError.Error()
		}
	}
	setLabelText(g.opencodeLabel, opencodeText)

	// Model bundle status.
	missing := engine.MissingBundleFiles(engine.ModelsDir(g.paths))
	if len(missing) == 0 {
		setLabelText(g.bundleLabel, "語音模型：SenseVoice int8 + Silero VAD 已就緒（models\\sherpa）")
	} else {
		setLabelText(g.bundleLabel, fmt.Sprintf("語音模型：缺少 %d 個檔案（%s），請重新安裝本程式", len(missing), strings.Join(missing, ", ")))
	}
	setLabelText(g.routeLabel, g.routeLine())

	// URL from url.txt.
	urlText := ""
	if data, err := os.ReadFile(g.paths.URLFile); err == nil {
		urlText = strings.TrimSpace(string(data))
	}
	if urlText != g.currentURL {
		g.currentURL = urlText
		if urlText == "" {
			_ = g.urlEdit.SetText("")
		} else {
			_ = g.urlEdit.SetText(urlText)
		}
	}

	startEnabled := false
	stopEnabled := false
	enableEnabled := false
	disableEnabled := false
	if !busy && statusErr == nil {
		if installed {
			startEnabled = svcState == svc.Stopped
			stopEnabled = svcState == svc.Running || svcState == svc.StartPending
			disableEnabled = true
		} else {
			startEnabled = !manualRunning
			stopEnabled = manualRunning
			enableEnabled = true
		}
	}
	g.startBtn.SetEnabled(startEnabled)
	g.stopBtn.SetEnabled(stopEnabled)
	g.enableBtn.SetEnabled(enableEnabled)
	g.disableBtn.SetEnabled(disableEnabled)
	g.copyBtn.SetEnabled(urlText != "")
	g.openBtn.SetEnabled(urlText != "")
	g.pairBtn.SetEnabled(urlText != "" && !busy)
	if g.recovery != nil {
		g.recovery.refreshStatus()
	}
	g.appendNewLog()
}

// engineStatusSnapshot returns the foreground engine's status. When the
// Windows service owns the engine, the GUI only knows the public URL from
// url.txt, which is already handled separately.
func (g *gui) engineStatusSnapshot() engine.Status {
	if st, ok := g.engine.Status(); ok {
		return st
	}
	return engine.Status{PublicURL: g.currentURL}
}

func (g *gui) appendNewLog() {
	now := time.Now()
	day := now.Format("2006-01-02")
	path := tunnel.LogPathFor(g.paths.Logs, now)
	if g.logDay != day {
		// A new calendar day starts a new file: follow it from the beginning
		// and drop yesterday's lines from the panel.
		g.logDay = day
		g.logOffset = 0
		g.logLines = 0
		g.lastLog = ""
		_ = g.logEdit.SetText("")
	}
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return
	}
	size := info.Size()
	if size < g.logOffset {
		// The file was truncated or replaced; start over with what is there now.
		g.logOffset = 0
		g.logLines = 0
		g.lastLog = ""
		_ = g.logEdit.SetText("")
	}
	if size == g.logOffset {
		return
	}
	prev := g.logOffset
	start := prev
	const maxChunk = 64 * 1024
	if size-start > maxChunk {
		start = size - maxChunk
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxChunk+1))
	if err != nil || len(data) == 0 {
		return
	}
	g.logOffset = start + int64(len(data))
	text := string(data)
	if start > prev {
		// We skipped ahead over a large backlog; begin at the next full line.
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			return
		}
		text = text[idx+1:]
	}
	if text == "" {
		return
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	g.logEdit.AppendText(text)
	g.logLines += strings.Count(text, "\n")
	// Keep only the newest maxLogLines lines in the panel; the daily file on
	// disk stays complete until the 7-day retention removes it.
	if g.logLines > maxLogLines {
		all := strings.ReplaceAll(g.logEdit.Text(), "\r\n", "\n")
		all = strings.TrimSuffix(all, "\n")
		lines := strings.Split(all, "\n")
		if len(lines) > maxLogLines {
			lines = lines[len(lines)-maxLogLines:]
			_ = g.logEdit.SetText(strings.Join(lines, "\r\n") + "\r\n")
		}
		g.logLines = len(lines)
	}
	length := g.logEdit.TextLength()
	g.logEdit.SetTextSelection(length, length)
	g.logEdit.ScrollToCaret()
}
