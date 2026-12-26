package main

// login.go — the DeepSeek API key. `dsh-pico login` asks for the key without
// echoing it, checks it against the API and keeps it in auth.json, owner-only.
// Every request carries it as `Authorization: Bearer <key>`.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// grant — what auth.json holds: the API key and when it was saved.
type grant struct {
	APIKey  string `json:"api_key,omitempty"`
	SavedAt string `json:"saved_at,omitempty"`
}

// readGrant читает auth.json: отсутствие файла — не ошибка (found=false),
// нечитаемый или битый файл — ошибка, чтобы вызывающий не принял его
// за чистый лист и не затёр ключ.
func readGrant() (g *grant, found bool, err error) {
	path := configPath("auth.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm() != 0o600 {
		_ = os.Chmod(path, 0o600)
	}
	g = &grant{}
	if err := json.Unmarshal(raw, g); err != nil {
		return nil, true, fmt.Errorf("auth.json: %w", err)
	}
	return g, true, nil
}

// loadGrant читает auth.json; отсутствие файла и битый файл — nil.
func loadGrant() *grant {
	g, _, err := readGrant()
	if err != nil {
		return nil
	}
	return g
}

// saveGrant пишет auth.json атомарно и только владельцу.
func saveGrant(g *grant) error {
	path := configPath("auth.json")
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(g, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "auth-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// apiKey возвращает сохранённый ключ или пустую строку.
func apiKey() string {
	if g := loadGrant(); g != nil {
		return g.APIKey
	}
	return ""
}

// signIn спрашивает ключ, проверяет его и сохраняет.
func signIn(ctx context.Context) error {
	key, err := readSecret("DeepSeek API key: ")
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("no key entered")
	}
	if err := checkKey(ctx, key); err != nil {
		return err
	}
	g := &grant{APIKey: key, SavedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := saveGrant(g); err != nil {
		return err
	}
	fmt.Printf("Saved. The key is in %s\n", configPath("auth.json"))
	return nil
}

// signOut забывает ключ.
func signOut() error {
	g, found, err := readGrant()
	if err != nil {
		return fmt.Errorf("sign out: %w", err)
	}
	if !found {
		return nil
	}
	g.APIKey, g.SavedAt = "", ""
	return saveGrant(g)
}

// checkKey проверяет ключ запросом к /models: 200 — годится, 401 — нет.
func checkKey(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/models", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("check the key: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("the key was rejected: %s", strings.TrimSpace(string(body)))
	default:
		return fmt.Errorf("check the key: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// readSecret читает строку без эха, когда на входе терминал; из пайпа — как есть.
// Читает общий буфер stdin: после REPL там уже может лежать набранное, и второй
// bufio.Reader на том же дескрипторе потерял бы его. Ключ может прийти без
// перевода строки на конце — для читателя это не ошибка.
func readSecret(prompt string) (string, error) {
	fmt.Print(prompt)
	read := func() (string, error) {
		line, err := stdinReader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return strings.TrimSpace(line), err
	}
	if !isTerminal(os.Stdin) {
		return read()
	}
	restore, err := echoOff()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dsh-pico: cannot turn the echo off; the key will be visible")
		line, readErr := read()
		fmt.Println()
		return line, readErr
	}
	line, readErr := read()
	restore()
	fmt.Println()
	return line, readErr
}

// isTerminal — на входе терминал, а не файл или пайп.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// echoOff выключает эхо ввода и возвращает функцию восстановления. На Windows
// без syscall эхо не выключить: ключ там виден при вводе.
func echoOff() (func(), error) {
	if runtime.GOOS == "windows" {
		return func() {}, errors.New("no echo control")
	}
	if err := stty("-echo"); err != nil {
		return func() {}, err
	}
	return func() { _ = stty("echo") }, nil
}

// stty переключает эхо на терминале ввода.
func stty(arg string) error {
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}
