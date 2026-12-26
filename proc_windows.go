//go:build windows

package main

// proc_windows.go — запуск команды через PowerShell и убийство дерева процессов.

import (
	"os/exec"
	"strconv"
	"syscall"
)

// shellCommand собирает команду оболочки для этой ОС. PowerShell понимает
// и привычные псевдонимы (ls, cat, rm), и свои командлеты; профиль не грузим,
// чтобы пользовательские скрипты не меняли поведение.
func shellCommand(command string) *exec.Cmd {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

// killTree убивает команду вместе с потомками: taskkill /T обходит дерево.
func killTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Run()
	_ = cmd.Process.Kill()
}

// shellName — как оболочка называется в описании инструмента.
const shellName = "powershell -NoProfile -NonInteractive -Command"
