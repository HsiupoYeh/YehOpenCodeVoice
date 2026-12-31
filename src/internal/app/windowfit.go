package app

import (
	"golang.org/x/sys/windows"

	"github.com/lxn/win"
)

var (
	user32DLL = windows.NewLazySystemDLL("user32.dll")

	procAllowSetForegroundWindow = user32DLL.NewProc("AllowSetForegroundWindow")
	procGetLastActivePopup       = user32DLL.NewProc("GetLastActivePopup")
	procIsWindow                 = user32DLL.NewProc("IsWindow")
)

func allowSetForegroundWindow(pid uint32) {
	if procAllowSetForegroundWindow.Find() == nil {
		procAllowSetForegroundWindow.Call(uintptr(pid))
	}
}

func getLastActivePopup(hwnd win.HWND) win.HWND {
	if hwnd == 0 || procGetLastActivePopup.Find() != nil {
		return 0
	}
	r, _, _ := procGetLastActivePopup.Call(uintptr(hwnd))
	return win.HWND(r)
}

func isWindow(hwnd win.HWND) bool {
	if hwnd == 0 || procIsWindow.Find() != nil {
		return false
	}
	r, _, _ := procIsWindow.Call(uintptr(hwnd))
	return r != 0
}

func bringToForeground(hwnd win.HWND) {
	if !isWindow(hwnd) {
		return
	}
	if win.IsIconic(hwnd) {
		win.ShowWindow(hwnd, win.SW_RESTORE)
	} else {
		win.ShowWindow(hwnd, win.SW_SHOW)
	}
	win.BringWindowToTop(hwnd)
	win.SetWindowPos(hwnd, win.HWND_TOPMOST, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_SHOWWINDOW)
	win.SetWindowPos(hwnd, win.HWND_NOTOPMOST, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_SHOWWINDOW)
	win.SetForegroundWindow(hwnd)
	win.SetActiveWindow(hwnd)
}
