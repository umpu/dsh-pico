//go:build !(darwin || linux || windows)

package main

// terminal_size_other.go — на системах без ioctl ширина неизвестна.

func terminalWidth() int { return 80 }
