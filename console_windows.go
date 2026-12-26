//go:build windows

package main

// console_windows.go — ширина окна и включение ANSI в консоли Windows.

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleScreenBufferInfo = kernel32.NewProc("GetConsoleScreenBufferInfo")
	procGetConsoleMode             = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode             = kernel32.NewProc("SetConsoleMode")
)

// enableVirtualTerminalProcessing — флаг консоли, включающий ANSI-последовательности.
const enableVirtualTerminalProcessing = 0x0004

type coord struct {
	X int16
	Y int16
}

type smallRect struct {
	Left   int16
	Top    int16
	Right  int16
	Bottom int16
}

type consoleScreenBufferInfo struct {
	Size              coord
	CursorPosition    coord
	Attributes        uint16
	Window            smallRect
	MaximumWindowSize coord
}

// terminalWidth — ширина окна консоли в клетках.
func terminalWidth() int {
	var info consoleScreenBufferInfo
	handle := uintptr(os.Stdout.Fd())
	if ok, _, _ := procGetConsoleScreenBufferInfo.Call(handle, uintptr(unsafe.Pointer(&info))); ok == 0 {
		return 80
	}
	width := int(info.Window.Right-info.Window.Left) + 1
	if width < 20 {
		return 80
	}
	return width
}

// enableVirtualTerminal включает разбор ANSI-последовательностей в консоли:
// без этого цвета и перерисовка строки выглядят как мусор.
func enableVirtualTerminal() {
	handle := uintptr(os.Stdout.Fd())
	var mode uint32
	if ok, _, _ := procGetConsoleMode.Call(handle, uintptr(unsafe.Pointer(&mode))); ok == 0 {
		return
	}
	procSetConsoleMode.Call(handle, uintptr(mode|enableVirtualTerminalProcessing))
}
