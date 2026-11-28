//go:build !windows

package sdr

import "os/exec"

func hideWindow(cmd *exec.Cmd) {}
