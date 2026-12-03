//go:build !windows

package pm

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func KillProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}

	useGroup := cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid

	// Send SIGTERM to the entire process group when configured, otherwise to the process.
	var termErr error
	if useGroup {
		termErr = syscall.Kill(-pid, syscall.SIGTERM)
		if termErr != nil && !errors.Is(termErr, syscall.ESRCH) {
			termErr = syscall.Kill(pid, syscall.SIGTERM)
		}
	} else {
		termErr = syscall.Kill(pid, syscall.SIGTERM)
	}
	if errors.Is(termErr, syscall.ESRCH) {
		// Process / group already gone.
		return
	}

	// Race-free progressive polling via kill(pid, 0) instead of reading cmd.ProcessState.
	deadline := time.Now().Add(3 * time.Second)
	delay := 20 * time.Millisecond
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid, useGroup) {
			return
		}
		time.Sleep(delay)
		if delay < 100*time.Millisecond {
			delay += 20 * time.Millisecond
		}
	}

	if useGroup {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
}

func isProcessAlive(pid int, useGroup bool) bool {
	if useGroup {
		err := syscall.Kill(-pid, 0)
		return err == nil || !errors.Is(err, syscall.ESRCH)
	}
	err := syscall.Kill(pid, 0)
	return err == nil || !errors.Is(err, syscall.ESRCH)
}
