package web

import (
	"os/exec"
	"runtime"
)

// OpenBrowser launches the user's default web browser to url on Windows, macOS, or Linux.
func OpenBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
