//go:build darwin || linux

package main

// platform_unix.go — терминал на Unix: посимвольный режим (termios) и ширина
// окна (ioctl TIOCGWINSZ). Без эха, без канонического ввода и без сигналов,
// чтобы стрелки и Ctrl-C приходили байтами.

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// termiosGet и termiosSet — запросы ioctl для чтения и записи termios.
// У Darwin и Linux они разные, а пакет syscall объявляет константы только
// своей системы, поэтому значения заданы явно.
var termiosGet, termiosSet uintptr

func init() {
	if runtime.GOOS == "darwin" {
		termiosGet, termiosSet = 0x40487413, 0x80487414 // TIOCGETA, TIOCSETA
		return
	}
	termiosGet, termiosSet = 0x5401, 0x5402 // TCGETS, TCSETS
}

// makeRaw переводит терминал в посимвольный режим и возвращает восстановление.
func makeRaw(fd int) (func(), error) {
	var old syscall.Termios
	if err := ioctlTermios(fd, termiosGet, unsafe.Pointer(&old)); err != nil {
		return nil, err
	}
	raw := old
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG
	// IXON оставил бы Ctrl-S/Ctrl-Q замораживать вывод, IEXTEN — Ctrl-V
	// съедать следующий символ.
	raw.Iflag &^= syscall.IXON | syscall.IEXTEN
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := ioctlTermios(fd, termiosSet, unsafe.Pointer(&raw)); err != nil {
		return nil, err
	}
	return func() { ioctlTermios(fd, termiosSet, unsafe.Pointer(&old)) }, nil
}

// ioctlTermios вызывает ioctl с указателем на termios.
func ioctlTermios(fd int, request uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

// winsize — размер окна терминала в знакоместах.
type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// terminalWidth возвращает ширину окна или 80, если узнать не удалось.
func terminalWidth() int {
	ws := winsize{}
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		uintptr(os.Stdout.Fd()),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
		0, 0, 0,
	)
	if errno != 0 || ws.Col == 0 {
		return 80
	}
	return int(ws.Col)
}
