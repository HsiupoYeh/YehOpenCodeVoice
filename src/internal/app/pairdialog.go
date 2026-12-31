package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/lxn/walk"
	qrcode "github.com/skip2/go-qrcode"

	"yehopencodevoice/internal/opencode"
	"yehopencodevoice/internal/tunnel"
)

// pairState is the mutable state of the pairing dialog.
type pairState struct {
	owner   walk.Form
	icon    *walk.Icon
	cfg     tunnel.Config
	paths   tunnel.Paths
	logf    func(string, ...any)
	client  *opencode.Client
	dlg     *walk.Dialog
	qr      *walk.CustomWidget
	urlEdit *walk.LineEdit
	expiry  *walk.Label
	status  *walk.Label

	link      string
	matrix    [][]bool
	expiresAt time.Time
	running   bool
}

// showPairDialog opens the "配對手機" dialog. It asks OpenCode itself for a
// one-time pairing code (POST /api/pair) and wraps it in a link on our own
// OpenTunnel public origin. The phone scans the QR, hits
// https://<public>/auth/connect/<code>, and OpenCode issues its own session
// cookie for that host.
func showPairDialog(owner walk.Form, icon *walk.Icon, cfg tunnel.Config, paths tunnel.Paths, logf func(string, ...any)) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	publicURL := ""
	if data, err := os.ReadFile(paths.URLFile); err == nil {
		publicURL = strings.TrimSpace(string(data))
	}
	if publicURL == "" {
		walk.MsgBox(owner, windowTitle, "尚未取得 OpenTunnel 公開網址。\n請先按「啟動」並確認狀態列顯示公開 URL，再試一次。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}

	svc, err := opencode.Discover(cfg.OpenCodeServiceFile)
	if err != nil {
		// If the user explicitly configured a URL, allow the password to come
		// from the discovered file only; otherwise report the discovery error.
		walk.MsgBox(owner, windowTitle, "找不到 OpenCode 背景服務：\n"+err.Error()+"\n\n請先開啟 OpenCode 桌面版（或啟動它的共享背景服務）。", walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	if strings.TrimSpace(cfg.OpenCodeURL) != "" {
		svc.URL = cfg.OpenCodeURL
	}
	client := opencode.NewClient(svc)

	ps := &pairState{
		owner:  owner,
		icon:   icon,
		cfg:    cfg,
		paths:  paths,
		logf:   logf,
		client: client,
	}
	if err := ps.build(); err != nil {
		logf("建立配對視窗失敗：%v", err)
		walk.MsgBox(owner, windowTitle, "建立配對視窗失敗：\n"+err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	defer ps.dlg.Dispose()

	if err := ps.mintPairing(publicURL); err != nil {
		ps.setStatus("產生配對碼失敗："+err.Error(), true)
		ps.setExpiry("—")
		ps.logf("產生配對碼失敗：%v", err)
	} else {
		ps.setStatus("請用手機掃描 QR Code，或用相機／瀏覽器開啟連結。", false)
	}
	ps.running = true
	go ps.tickLoop()
	ps.dlg.Run()
	ps.running = false
}

func (ps *pairState) build() error {
	dlg, err := walk.NewDialogWithFixedSize(ps.owner)
	if err != nil {
		return err
	}
	ps.dlg = dlg
	if ps.icon != nil {
		_ = dlg.SetIcon(ps.icon)
	}
	_ = dlg.SetTitle("配對手機／裝置")
	_ = dlg.SetSize(walk.Size{Width: 430, Height: 620})

	layout := walk.NewVBoxLayout()
	_ = layout.SetMargins(walk.Margins{HNear: 12, VNear: 12, HFar: 12, VFar: 12})
	_ = layout.SetSpacing(8)
	_ = dlg.SetLayout(layout)

	if l, e := walk.NewLabel(dlg); e == nil {
		_ = l.SetText("用手機相機掃描 QR Code，登入同一套 OpenCode（一次性、限時有效）：")
	}
	ps.expiry, err = newEllipsisLabel(dlg)
	if err != nil {
		return err
	}
	setLabelText(ps.expiry, "有效期：—")

	ps.qr, err = walk.NewCustomWidgetPixels(dlg, 0, func(canvas *walk.Canvas, _ walk.Rectangle) error {
		bounds := ps.qr.ClientBoundsPixels()
		if bounds.Width <= 0 || bounds.Height <= 0 {
			return nil
		}
		white, err := walk.NewSolidColorBrush(walk.RGB(255, 255, 255))
		if err != nil {
			return err
		}
		defer white.Dispose()
		black, err := walk.NewSolidColorBrush(walk.RGB(0, 0, 0))
		if err != nil {
			return err
		}
		defer black.Dispose()
		if err := canvas.FillRectanglePixels(white, bounds); err != nil {
			return err
		}
		matrix := ps.matrix
		n := len(matrix)
		if n == 0 {
			return nil
		}
		size := bounds.Width
		if bounds.Height < size {
			size = bounds.Height
		}
		inner := size - 12
		scale := inner / n
		if scale < 1 {
			scale = 1
		}
		side := scale * n
		x0 := bounds.X + (bounds.Width-side)/2
		y0 := bounds.Y + (bounds.Height-side)/2
		for row := 0; row < n; row++ {
			for col := 0; col < n; col++ {
				if !matrix[row][col] {
					continue
				}
				if err := canvas.FillRectanglePixels(black, walk.Rectangle{
					X:      x0 + col*scale,
					Y:      y0 + row*scale,
					Width:  scale,
					Height: scale,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_ = ps.qr.SetMinMaxSize(walk.Size{Width: 320, Height: 320}, walk.Size{})
	_ = layout.SetStretchFactor(ps.qr, 1)

	ps.urlEdit, err = walk.NewLineEdit(dlg)
	if err != nil {
		return err
	}
	_ = ps.urlEdit.SetReadOnly(true)

	ps.status, err = newEllipsisLabel(dlg)
	if err != nil {
		return err
	}
	setLabelText(ps.status, "準備中…")

	buttons, err := walk.NewComposite(dlg)
	if err != nil {
		return err
	}
	buttonLayout := walk.NewHBoxLayout()
	_ = buttonLayout.SetMargins(walk.Margins{})
	_ = buttonLayout.SetSpacing(8)
	_ = buttons.SetLayout(buttonLayout)
	if _, e := walk.NewHSpacer(buttons); e != nil {
		return e
	}
	copyBtn, err := walk.NewPushButton(buttons)
	if err != nil {
		return err
	}
	_ = copyBtn.SetText("複製連結")
	copyBtn.Clicked().Attach(func() {
		if ps.link == "" {
			return
		}
		if err := walk.Clipboard().SetText(ps.link); err != nil {
			ps.logf("複製配對連結失敗：%v", err)
		} else {
			ps.setStatus("已複製配對連結。", false)
		}
	})
	openBtn, err := walk.NewPushButton(buttons)
	if err != nil {
		return err
	}
	_ = openBtn.SetText("在電腦開啟")
	openBtn.Clicked().Attach(func() {
		if ps.link == "" {
			return
		}
		if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", ps.link).Start(); err != nil {
			ps.logf("開啟配對連結失敗：%v", err)
		}
	})
	regenBtn, err := walk.NewPushButton(buttons)
	if err != nil {
		return err
	}
	_ = regenBtn.SetText("重新產生")
	regenBtn.Clicked().Attach(func() {
		publicURL := ""
		if data, e := os.ReadFile(ps.paths.URLFile); e == nil {
			publicURL = strings.TrimSpace(string(data))
		}
		if err := ps.mintPairing(publicURL); err != nil {
			ps.setStatus("重新產生失敗："+err.Error(), true)
			ps.logf("重新產生配對碼失敗：%v", err)
			return
		}
		ps.setStatus("已產生新的配對碼，舊的已失效。", false)
	})
	closeBtn, err := walk.NewPushButton(buttons)
	if err != nil {
		return err
	}
	_ = closeBtn.SetText("關閉")
	closeBtn.Clicked().Attach(func() { ps.dlg.Accept() })
	_ = dlg.SetCancelButton(closeBtn)

	return nil
}

// mintPairing asks OpenCode for a fresh one-time code and refreshes the QR.
func (ps *pairState) mintPairing(publicURL string) error {
	if publicURL == "" {
		return fmt.Errorf("尚未取得 OpenTunnel 公開網址")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := ps.client.CreatePairing(ctx)
	if err != nil {
		return err
	}
	link, err := opencode.PublicPairURL(publicURL, p.Code)
	if err != nil {
		return err
	}
	code, err := qrcode.New(link, qrcode.Medium)
	if err != nil {
		return err
	}
	matrix := code.Bitmap()
	ps.dlg.Synchronize(func() {
		ps.link = link
		ps.matrix = matrix
		ps.expiresAt = p.ExpiresAt()
		_ = ps.urlEdit.SetText(link)
		_ = ps.qr.Invalidate()
		ps.updateExpiry()
	})
	ps.logf("已產生一次性配對連結（有效 %d 秒）", p.ExpiresIn)
	return nil
}

func (ps *pairState) tickLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if !ps.running || ps.dlg == nil || ps.dlg.IsDisposed() {
			return
		}
		ps.dlg.Synchronize(ps.updateExpiry)
	}
}

func (ps *pairState) updateExpiry() {
	if ps.dlg == nil || ps.dlg.IsDisposed() {
		return
	}
	if ps.expiresAt.IsZero() {
		setLabelText(ps.expiry, "有效期：—")
		return
	}
	remaining := time.Until(ps.expiresAt)
	if remaining <= 0 {
		setLabelText(ps.expiry, "有效期：已過期（請按「重新產生」取得新 QR Code）")
		return
	}
	setLabelText(ps.expiry, "有效期剩下："+opencode.FormatExpiry(remaining)+"（一次性使用）")
}

func (ps *pairState) setStatus(text string, isErr bool) {
	if ps.dlg == nil || ps.dlg.IsDisposed() || ps.status == nil {
		return
	}
	ps.dlg.Synchronize(func() {
		setLabelText(ps.status, text)
	})
	if isErr {
		ps.logf("%s", text)
	}
}

func (ps *pairState) setExpiry(text string) {
	if ps.expiry != nil {
		setLabelText(ps.expiry, "有效期："+text)
	}
}
