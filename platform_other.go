//go:build !(darwin || linux)

package main

// platform_other.go — на системах без termios строка читается как поток.

import "errors"

// errNoTermios — правка строки недоступна: readLine вернётся к простому чтению.
var errNoTermios = errors.New("termios is not available")

// makeRaw всегда отказывает, поэтому ввод идёт без правки строки.
func makeRaw(fd int) (func(), error) { return nil, errNoTermios }
