//go:build linux || darwin

package runs

import (
	"os/exec"
	"syscall"
)

func startProcess(cmd *exec.Cmd) (kill func(), cleanup func(), err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = cmd.Start(); err != nil {
		return nil, nil, err
	}
	group := cmd.Process.Pid
	kill = func() { _ = syscall.Kill(-group, syscall.SIGKILL) }
	return kill, kill, nil
}
