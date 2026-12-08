//go:build windows

package cli

import (
	"os/exec"
	"syscall"
)

func detachCmd(cmd *exec.Cmd) {
	// DETACHED_PROCESS (0x00000008) | CREATE_NO_WINDOW (0x08000000)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x00000008 | 0x08000000,
	}
}
