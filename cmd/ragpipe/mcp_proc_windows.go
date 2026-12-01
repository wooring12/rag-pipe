//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// 윈도우 프로세스 생성 표시(Win32 CreateProcess).
const (
	createNewProcessGroup  = 0x00000200
	createNoWindow         = 0x08000000 // 창 없는 콘솔: 자식(pg_ctl, llama-server)도 창을 띄우지 않는다
	createBreakawayFromJob = 0x01000000 // 부모가 작업 개체에 묶여 있어도 함께 종료되지 않게 한다
)

// breakawayMatters 가 참이면, 작업 개체 탈출이 거부됐을 때 탈출 없이 한 번 더 시도한다.
const breakawayMatters = true

// detachProcess 는 자식을 창 없이, 이 프로세스가 끝나도 살아남게 띄우도록 설정한다.
func detachProcess(cmd *exec.Cmd, breakaway bool) {
	flags := uint32(createNewProcessGroup | createNoWindow)
	if breakaway {
		flags |= createBreakawayFromJob
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
}
