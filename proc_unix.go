//go:build unix

package main

// proc_unix.go — запуск команды в своей группе процессов: по таймауту
// убивается вся группа, а не только сама оболочка.

import (
	"os/exec"
	"syscall"
)

// shellCommand собирает команду оболочки для этой ОС.
func shellCommand(command string) *exec.Cmd {
	cmd := exec.Command("bash", "-lc", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// killTree убивает команду вместе с потомками.
func killTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// shellName — как оболочка называется в описании инструмента.
const shellName = "bash -lc"
