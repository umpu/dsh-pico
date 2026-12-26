package main

// shell_test.go — свойства shell (каталог, окружение, ввод) и чистка вывода.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Команда идёт в заданном каталоге, а не в каталоге программы.
func TestShellWorkdir(t *testing.T) {
	dir := t.TempDir()
	command := "pwd"
	if runtime.GOOS == "windows" {
		command = "(Get-Location).Path"
	}
	out := runShellIn(context.Background(), shellSpec{Command: command, Workdir: dir})
	if !strings.Contains(out, filepath.Base(dir)) {
		t.Fatalf("output %q does not look like %s", out, dir)
	}

	bad := runShellIn(context.Background(), shellSpec{Command: command, Workdir: filepath.Join(dir, "nope")})
	if !strings.Contains(bad, "workdir") {
		t.Fatalf("a missing workdir was not reported: %q", bad)
	}
}

// Переменные окружения доезжают до команды.
func TestShellEnv(t *testing.T) {
	command := "echo $DSH_TEST_GREETING"
	if runtime.GOOS == "windows" {
		command = "echo $env:DSH_TEST_GREETING"
	}
	out := runShellIn(context.Background(), shellSpec{
		Command: command,
		Env:     map[string]string{"DSH_TEST_GREETING": "hello-env"},
	})
	if !strings.Contains(out, "hello-env") {
		t.Fatalf("env did not reach the command: %q", out)
	}
}

// Текст на вход подаётся без heredoc и echo-пайпов.
func TestShellStdin(t *testing.T) {
	command := "cat"
	if runtime.GOOS == "windows" {
		command = "[Console]::In.ReadToEnd()"
	}
	out := runShellIn(context.Background(), shellSpec{Command: command, Stdin: "line-one\nline-two\n"})
	if !strings.Contains(out, "line-two") {
		t.Fatalf("stdin did not reach the command: %q", out)
	}
}

// Провал виден по шапке: код выхода, размер и время.
func TestShellFailureHeader(t *testing.T) {
	out := runShell(context.Background(), "exit 7", 10)
	if !strings.Contains(out, "exit status 7") {
		t.Fatalf("no exit status in %q", out)
	}
	if !strings.HasPrefix(out, "[exit status 7 · ") {
		t.Fatalf("no summary line in %q", out)
	}
	ok := runShell(context.Background(), "echo fine", 10)
	if strings.HasPrefix(ok, "[") {
		t.Fatalf("a successful command got a summary line: %q", ok)
	}
}

// ANSI-коды и сотня одинаковых строк не должны доезжать до модели.
func TestTidyOutput(t *testing.T) {
	raw := "\x1b[32mgreen\x1b[0m\n" + strings.Repeat("Compiling x\n", 5) + "done\n"
	got := tidyOutput(raw)
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("escape codes survived: %q", got)
	}
	if strings.Count(got, "Compiling x") != 1 || !strings.Contains(got, "×5") {
		t.Fatalf("repeats were not collapsed: %q", got)
	}
	if !strings.Contains(got, "done") || !strings.Contains(got, "green") {
		t.Fatalf("content was lost: %q", got)
	}
}

// Переопределение переменной хоста работает: второй copy того же ключа в
// окружении не появляется, иначе победителя выбирает libc, а не мы.
func TestShellEnvOverridesInherited(t *testing.T) {
	t.Setenv("DSH_TEST_OVERRIDE", "from-host")
	command := "echo $DSH_TEST_OVERRIDE"
	if runtime.GOOS == "windows" {
		command = "echo $env:DSH_TEST_OVERRIDE"
	}
	out := runShellIn(context.Background(), shellSpec{
		Command: command,
		Env:     map[string]string{"DSH_TEST_OVERRIDE": "from-tool"},
	})
	if !strings.Contains(out, "from-tool") {
		t.Fatalf("the tool value did not win: %q", out)
	}
	if strings.Contains(out, "from-host") {
		t.Fatalf("the host value was not replaced: %q", out)
	}
}

// В окружении команды каждый ключ встречается один раз.
func TestMergeEnvNoDuplicates(t *testing.T) {
	t.Setenv("DSH_TEST_DUP", "one")
	env := mergeEnv(map[string]string{"DSH_TEST_DUP": "two"})
	seen := 0
	for _, pair := range env {
		if strings.HasPrefix(pair, "DSH_TEST_DUP=") {
			seen++
			if pair != "DSH_TEST_DUP=two" {
				t.Fatalf("pair = %q, want the tool value", pair)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("the key is listed %d times, want once", seen)
	}
}

// Свойство max_output_bytes поднимает предел только на этот вызов.
func TestShellMaxOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(path, bytes.Repeat([]byte("abcdefghij\n"), 3000), 0o600); err != nil {
		t.Fatal(err)
	}
	command := "cat " + strconv.Quote(path)
	if runtime.GOOS == "windows" {
		command = "Get-Content -Raw " + strconv.Quote(path)
	}
	out := runShellIn(context.Background(), shellSpec{Command: command, MaxBytes: 4000})
	if len(out) > 8000 {
		t.Fatalf("output was not capped: %d bytes", len(out))
	}
	if !strings.Contains(out, "output cut in the middle") {
		t.Fatalf("no cut marker in %q", clip(out, 200))
	}
	head, tail := outputSplit(4000)
	if head+tail != 4000 || head <= tail {
		t.Fatalf("split = %d/%d", head, tail)
	}
	if h, tl := outputSplit(1); h+tl != 1000 {
		t.Fatalf("a tiny request was not lifted to the floor: %d/%d", h, tl)
	}
	if h, tl := outputSplit(10_000_000); h+tl != maxOutput {
		t.Fatalf("a huge request was not capped: %d/%d", h, tl)
	}
}
