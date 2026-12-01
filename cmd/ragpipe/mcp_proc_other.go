//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

const breakawayMatters = false

// detachProcess 는 자식을 새 세션으로 떼어, 이 프로세스나 터미널이 끝나도 살아남게 한다.
func detachProcess(cmd *exec.Cmd, breakaway bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
