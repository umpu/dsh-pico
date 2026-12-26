//go:build !windows

package main

// console_other.go — вне Windows консоль уже понимает ANSI.

// enableVirtualTerminal ничего не делает: включать нечего.
func enableVirtualTerminal() {}
