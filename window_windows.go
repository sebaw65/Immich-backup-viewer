package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

func showError(msg string) {
	t, _ := syscall.UTF16PtrFromString(msg)
	c, _ := syscall.UTF16PtrFromString("Backup Viewer for Immich")
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x10)
}

// openBrowser shows the page in an Edge or Chrome app window with its own profile, or in the default browser.
func openBrowser(url, profile string) error {
	for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		if root == "" {
			continue
		}
		for _, p := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
			exe := filepath.Join(root, p)
			if !isFile(exe) {
				continue
			}
			cmd := exec.Command(exe, "--app="+url, "--user-data-dir="+profile, "--start-maximized", "--no-first-run",
				"--no-default-browser-check", "--disable-sync", "--disable-background-mode", "--disable-features=msEdgeSidebarV2")
			cmd.Dir = os.Getenv("SystemRoot") // otherwise the browser keeps the backup drive as its working folder
			if cmd.Start() == nil {
				return nil
			}
		}
	}
	return openDefault(url)
}

func openDefault(url string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	cmd.Dir = os.Getenv("SystemRoot")
	return cmd.Start()
}
