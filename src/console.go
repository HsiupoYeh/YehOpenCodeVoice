package main

import (
	"os"
	"syscall"
)

var (
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	procAttachConsole = kernel32.NewProc("AttachConsole")
)

// attachConsole makes command-line modes visible when the release executable
// (linked as a GUI program, -H=windowsgui) is started from cmd.exe, PowerShell
// or a batch file without redirected output. If stdout is already valid (pipe
// or file redirection) it is left untouched.
func attachConsole() {
	if fi, err := os.Stdout.Stat(); err == nil && fi != nil {
		return
	}
	// ATTACH_PARENT_PROCESS = (DWORD)-1
	r, _, _ := procAttachConsole.Call(uintptr(0xFFFFFFFF))
	if r == 0 {
		return
	}
	out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	os.Stdout = out
	os.Stderr = out
}
