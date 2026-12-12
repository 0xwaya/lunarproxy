package main

import (
	"os/exec"
	"syscall"
)

// setParentDeathSignal makes the kernel terminate a child when lunarproxy
// dies, including SIGKILL or a panic where no user-space cleanup can run.
// The child keeps its own process group for explicit group teardown.
func setParentDeathSignal(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGTERM
}
