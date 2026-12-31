package app

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"yehopencodevoice/internal/recovery"
)

const recoveryHelpText = "如何取得 Discord Webhook：\r\n" +
	"1. 在 Discord 建立只有自己看得到的私人伺服器（命名「YehVoice驗證碼」或其他個人喜好名稱），並建立一個專門接收驗證碼的文字頻道（不要邀請其他人）。\r\n" +
	"2. 點該頻道的「編輯頻道 → 整合 → Webhook → 新增 Webhook」。\r\n" +
	"3. 在 Webhook 的「名稱」欄設定名稱（例如「YehVoice」）後，按「複製 Webhook URL」，貼到下方欄位。"

const (
	adThumbWidth  = 160
	adThumbHeight = 90
)

// recoveryTab is the 「驗證碼配對」 tab of the control panel. It reads and
// writes config\recovery.json only; secrets never appear in logs or errors.
type recoveryTab struct {
	g    *gui
	page *walk.TabPage
	path string

	statusLabel *walk.Label
	enabledChk  *walk.CheckBox
	webhookEdit *walk.LineEdit
	showChk     *walk.CheckBox
	hintLabel   *walk.Label
	saveBtn     *walk.PushButton
	clearBtn    *walk.PushButton

	adViews  []*walk.ImageView
	adLabels []*walk.Label
	adImages []walk.Image

	saved   recovery.Settings
	loadErr bool
}

func (g *gui) newRecoveryTab() (*recoveryTab, error) {
	page, err := walk.NewTabPage()
	if err != nil {
		return nil, err
	}
	_ = page.SetTitle("驗證碼配對")

	t := &recoveryTab{
		g:    g,
		page: page,
		path: recovery.SettingsPath(g.paths.Config),
	}

	layout := walk.NewVBoxLayout()
	_ = layout.SetMargins(walk.Margins{HNear: 10, VNear: 8, HFar: 10, VFar: 8})
	_ = layout.SetSpacing(6)
	_ = page.SetLayout(layout)

	statusRow, err := walk.NewComposite(page)
	if err != nil {
		return nil, err
	}
	statusLayout := walk.NewHBoxLayout()
	_ = statusLayout.SetMargins(walk.Margins{})
	_ = statusLayout.SetSpacing(6)
	_ = statusRow.SetLayout(statusLayout)
	if _, err := newFocusSink(statusRow); err != nil {
		return nil, err
	}
	if l, e := walk.NewLabel(statusRow); e == nil {
		_ = l.SetText("狀態：")
	}
	t.statusLabel, err = newEllipsisLabel(statusRow)
	if err != nil {
		return nil, err
	}

	t.enabledChk, err = walk.NewCheckBox(page)
	if err != nil {
		return nil, err
	}
	_ = t.enabledChk.SetText("允許「驗證碼配對」功能")
	t.enabledChk.CheckStateChanged().Attach(func() { t.updateLabels() })

	helpGroup, err := walk.NewGroupBox(page)
	if err != nil {
		return nil, err
	}
	_ = helpGroup.SetTitle("如何取得 Discord Webhook")
	helpLayout := walk.NewVBoxLayout()
	_ = helpLayout.SetMargins(walk.Margins{HNear: 10, VNear: 6, HFar: 10, VFar: 6})
	_ = helpLayout.SetSpacing(2)
	_ = helpGroup.SetLayout(helpLayout)
	helpLabel, err := walk.NewLabel(helpGroup)
	if err != nil {
		return nil, err
	}
	_ = helpLabel.SetText(recoveryHelpText)

	if l, e := walk.NewLabel(page); e == nil {
		_ = l.SetText("Discord Webhook URL：")
	}
	t.webhookEdit, err = walk.NewLineEdit(page)
	if err != nil {
		return nil, err
	}
	t.webhookEdit.SetPasswordMode(true)
	t.webhookEdit.TextChanged().Attach(func() { t.updateLabels() })

	t.showChk, err = walk.NewCheckBox(page)
	if err != nil {
		return nil, err
	}
	_ = t.showChk.SetText("顯示 Webhook URL")
	t.showChk.CheckStateChanged().Attach(func() { t.applyMask() })

	noteLabel, err := walk.NewLabel(page)
	if err != nil {
		return nil, err
	}
	_ = noteLabel.SetText("滑桿通過後才可發送 6 位數驗證碼（5 分鐘內有效、最多嘗試 5 次）；主機全體每 60 秒最多寄出一次（成功或失敗皆計入）。\r\n" +
		"Webhook 只留在本機設定檔，不會寫入日誌；廣告圖可到 ads 資料夾以同名 PNG 覆蓋替換。")

	actionRow, err := walk.NewComposite(page)
	if err != nil {
		return nil, err
	}
	actionLayout := walk.NewHBoxLayout()
	_ = actionLayout.SetMargins(walk.Margins{})
	_ = actionLayout.SetSpacing(8)
	_ = actionRow.SetLayout(actionLayout)
	t.saveBtn, err = walk.NewPushButton(actionRow)
	if err != nil {
		return nil, err
	}
	_ = t.saveBtn.SetText("儲存")
	t.saveBtn.Clicked().Attach(t.onSave)
	t.clearBtn, err = walk.NewPushButton(actionRow)
	if err != nil {
		return nil, err
	}
	_ = t.clearBtn.SetText("清除設定")
	t.clearBtn.Clicked().Attach(t.onClear)
	t.hintLabel, err = newEllipsisLabel(actionRow)
	if err != nil {
		return nil, err
	}

	if err := t.buildAdsGroup(page); err != nil {
		return nil, err
	}

	t.loadIntoFields()
	return t, nil
}

// buildAdsGroup adds the read-only verification-page ad preview: four fixed
// thumbnails with filename, actual dimensions and status, and no buttons.
func (t *recoveryTab) buildAdsGroup(page walk.Container) error {
	adsDir := recovery.AdDir(t.g.paths.Root)
	adsGroup, err := walk.NewGroupBox(page)
	if err != nil {
		return err
	}
	_ = adsGroup.SetTitle("驗證頁廣告圖（" + adsDir + "）")
	adsLayout := walk.NewHBoxLayout()
	_ = adsLayout.SetMargins(walk.Margins{HNear: 10, VNear: 6, HFar: 10, VFar: 8})
	_ = adsLayout.SetSpacing(12)
	_ = adsGroup.SetLayout(adsLayout)

	for _, spec := range recovery.AdSpecs {
		item, err := walk.NewComposite(adsGroup)
		if err != nil {
			return err
		}
		itemLayout := walk.NewVBoxLayout()
		_ = itemLayout.SetMargins(walk.Margins{})
		_ = itemLayout.SetSpacing(3)
		_ = item.SetLayout(itemLayout)

		iv, err := walk.NewImageView(item)
		if err != nil {
			return err
		}
		iv.SetMode(walk.ImageViewModeShrink)
		_ = iv.SetMinMaxSize(walk.Size{Width: adThumbWidth, Height: adThumbHeight}, walk.Size{Width: adThumbWidth, Height: adThumbHeight})
		_ = iv.SetToolTipText(adsDir + "\\" + spec.Name)

		label, err := walk.NewLabel(item)
		if err != nil {
			return err
		}
		_ = label.SetTextAlignment(walk.AlignCenter)
		_ = label.SetText(spec.Name + "\r\n實際尺寸：—\r\n狀態：檢查中…")

		t.adViews = append(t.adViews, iv)
		t.adLabels = append(t.adLabels, label)
		t.adImages = append(t.adImages, nil)
	}
	return nil
}

// refreshAds re-reads the four fixed ad images from disk and updates the
// thumbnails, actual dimensions and states. Called whenever the tab is
// opened and after loading settings.
func (t *recoveryTab) refreshAds() {
	adsDir := recovery.AdDir(t.g.paths.Root)
	for i, spec := range recovery.AdSpecs {
		iv := t.adViews[i]
		info := recovery.InspectAd(adsDir, spec.Name)
		status := "未放置"
		dim := "—"
		var img walk.Image
		if info.Exists {
			if !info.Valid {
				status = "無法解碼 PNG"
			} else {
				loaded, err := walk.NewImageFromFile(filepath.Join(adsDir, spec.Name))
				if err != nil {
					status = "無法載入圖片"
				} else {
					img = loaded
					dim = fmt.Sprintf("%d × %d px", info.Width, info.Height)
					if info.Width == spec.Width && info.Height == spec.Height {
						status = "已放置"
					} else {
						status = fmt.Sprintf("已放置（建議 %d×%d）", spec.Width, spec.Height)
					}
				}
			}
		}
		old := t.adImages[i]
		if img != nil {
			_ = iv.SetImage(img)
			t.adImages[i] = img
		} else {
			_ = iv.SetImage(nil)
			t.adImages[i] = nil
		}
		if old != nil {
			old.Dispose()
		}
		_ = t.adLabels[i].SetText(fmt.Sprintf("%s\r\n實際尺寸：%s\r\n狀態：%s", spec.Name, dim, status))
	}
}

// loadIntoFields reads recovery.json and fills the masked fields. A saved
// webhook is shown masked until the user asks to reveal it.
func (t *recoveryTab) loadIntoFields() {
	s, err := recovery.LoadFile(t.path)
	t.saved = s
	t.loadErr = err != nil
	t.enabledChk.SetChecked(s.Enabled)
	_ = t.webhookEdit.SetText(s.WebhookURL)
	t.showChk.SetChecked(false)
	t.applyMask()
	t.updateLabels()
	t.refreshAds()
}

func (t *recoveryTab) applyMask() {
	show := t.showChk != nil && t.showChk.Checked()
	t.webhookEdit.SetPasswordMode(!show)
	// EM_SETPASSWORDCHAR does not repaint the edit control on its own.
	hwnd := t.webhookEdit.Handle()
	win.InvalidateRect(hwnd, nil, true)
	win.UpdateWindow(hwnd)
}

// refreshStatus reloads the on-disk state (called by the GUI timer) without
// touching what the user is currently typing.
func (t *recoveryTab) refreshStatus() {
	s, err := recovery.LoadFile(t.path)
	t.saved = s
	t.loadErr = err != nil
	t.updateLabels()
}

func (t *recoveryTab) dirty() bool {
	if t.enabledChk.Checked() != t.saved.Enabled {
		return true
	}
	return strings.TrimSpace(t.webhookEdit.Text()) != t.saved.WebhookURL
}

func (t *recoveryTab) updateLabels() {
	status := t.saved.StatusText()
	if t.loadErr {
		status = "未啟用（設定檔 recovery.json 無法讀取）"
	}
	setLabelText(t.statusLabel, status)
	hint := ""
	if t.dirty() {
		hint = "尚有未儲存的變更（按「儲存」才生效）"
	} else if t.loadErr {
		hint = "可按「清除設定」刪除無法讀取的設定檔後重新設定"
	}
	setLabelText(t.hintLabel, hint)
}

func (t *recoveryTab) onSave() {
	webhook, err := recovery.ValidWebhookURL(t.webhookEdit.Text())
	if err != nil {
		walk.MsgBox(t.g.mw, windowTitle, err.Error(), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	next := recovery.Settings{
		Enabled:    t.enabledChk.Checked(),
		WebhookURL: webhook,
	}
	if err := recovery.SaveFile(t.path, next); err != nil {
		walk.MsgBox(t.g.mw, windowTitle, "儲存設定失敗：\n"+err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	t.saved = next
	t.loadErr = false
	_ = t.webhookEdit.SetText(next.WebhookURL)
	t.showChk.SetChecked(false)
	t.applyMask()
	t.updateLabels()
	if next.Active() {
		t.g.logf("驗證碼配對設定已儲存：已啟用")
	} else {
		t.g.logf("驗證碼配對設定已儲存：%s", next.StatusText())
	}
}

func (t *recoveryTab) onClear() {
	answer := walk.MsgBox(t.g.mw, windowTitle,
		"確定要清除「驗證碼配對」的設定嗎？\r\n\r\n清除後會刪除已儲存的 Webhook，功能立即停用。\r\n（Discord 端的 Webhook 需您自行到 Discord 刪除。）",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion|walk.MsgBoxDefButton2)
	if answer != walk.DlgCmdYes {
		return
	}
	if err := recovery.ClearFile(t.path); err != nil {
		walk.MsgBox(t.g.mw, windowTitle, err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	t.saved = recovery.Settings{}
	t.loadErr = false
	t.enabledChk.SetChecked(false)
	_ = t.webhookEdit.SetText("")
	t.showChk.SetChecked(false)
	t.applyMask()
	t.updateLabels()
	t.g.logf("已清除驗證碼配對設定")
}
