//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func showError(msg string) { fmt.Fprintln(os.Stderr, msg) }

func openBrowser(url, _ string) error { return openDefault(url) }

func openDefault(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
