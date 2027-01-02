//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func showError(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	if runtime.GOOS == "darwin" {
		return // a program started from Finder has a Terminal window
	}
	for _, c := range [][]string{{"zenity", "--error", "--no-markup", "--text=" + msg}, {"kdialog", "--error", msg}} {
		if exec.Command(c[0], c[1:]...).Run() == nil {
			return
		}
	}
}

func openBrowser(url, _ string) error { return openDefault(url) }

func openDefault(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
