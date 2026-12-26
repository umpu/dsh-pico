package main

// main.go — the terminal side of dsh-pico: a chat loop with one local tool
// (shell), two server-side web tools and image input. Chats live on disk
// between runs; the model sees the history of the active chat each turn.
// Commands: /new, /list, /session N, /close, /model, /image, /login, /help, /exit.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// defaultModel — модель по умолчанию: Flash понимает картинки, текст и вызовы инструментов.
const defaultModel = "deepseek-flash"

// defaultEffort — уровень размышлений по умолчанию.
const defaultEffort = "high"

// modelInfo — что умеет модель; список и уровни взяты из GET /v1/models.
type modelInfo struct {
	ID       string
	Name     string
	Images   bool
	Title    bool
	Web      bool
	Reminder bool
	Levels   []string
}

// models — доступные модели в порядке показа в /model.
var models = []modelInfo{
	{ID: "deepseek-flash", Name: "DeepSeek-V4.1-Flash", Images: true, Title: true, Web: true, Reminder: true, Levels: []string{"low", "high", "max"}},
	{ID: "deepseek-v4-pro", Name: "DeepSeek-V4-Pro", Images: false, Title: false, Web: false, Reminder: false, Levels: []string{"low", "high", "max"}},
}

// supportsTitle — сервер сам называет чат; v4-pro на такой запрос отвечает 400.
func supportsTitle(id string) bool {
	m, ok := findModel(id)
	return ok && m.Title
}

// supportsWeb — серверные поиск и чтение страниц есть только у Flash:
// на v4-pro тот же запрос отвечает 400.
func supportsWeb(id string) bool {
	m, ok := findModel(id)
	return ok && m.Web
}

// supportsReminder — документированное сообщение latest_reminder есть только
// у Flash: на v4-pro оно отвечает 400 «unavailable for model».
func supportsReminder(id string) bool {
	m, ok := findModel(id)
	return ok && m.Reminder
}

// findModel ищет модель по id.
func findModel(id string) (modelInfo, bool) {
	for _, m := range models {
		if m.ID == id {
			return m, true
		}
	}
	return modelInfo{}, false
}

// turnBudget — сколько живёт один вопрос, включая вызовы инструментов.
const turnBudget = 10 * time.Minute

// chat — один диалог: имя и история сообщений.
type chat struct {
	Name string    `json:"name"`
	Msgs []Message `json:"msgs"`
	// LastUsage — расход последнего запроса, для DSH_DEBUG; на диск не пишется.
	LastUsage tokenUsage `json:"-"`
}

// store — чаты в порядке открытия (номера по возрастанию), активный чат
// и выбранная модель.
type store struct {
	Chats   []*chat `json:"chats"`
	Current int     `json:"current"`
	Model   string  `json:"model,omitempty"`
	Effort  string  `json:"effort,omitempty"`
	// Version — раскладка файла: 1 значит «старые чаты первыми».
	Version int `json:"version,omitempty"`
}

// normalize приводит историю к рабочему виду: раскладку, модель, уровень
// и активный чат. Вызывается один раз после чтения файла.
func (s *store) normalize() {
	if s.Version < storeVersion {
		s.oldestFirst()
		s.Version = storeVersion
	}
	for _, ch := range s.Chats {
		if len(ch.Msgs) == 0 && strings.HasPrefix(ch.Name, "Chat ") {
			ch.Name = emptyChatName
		}
	}
	s.normalizeSettings()
	s.skipEmptyDraft()
}

// storeVersion — раскладка файла: 1 значит «старые чаты первыми».
const storeVersion = 1

// oldestFirst переворачивает историю старых версий: в них новые чаты лежали
// первыми, а номера сессий шли на убывание.
func (s *store) oldestFirst() {
	for i, j := 0, len(s.Chats)-1; i < j; i, j = i+1, j-1 {
		s.Chats[i], s.Chats[j] = s.Chats[j], s.Chats[i]
	}
	if len(s.Chats) > 0 {
		s.Current = len(s.Chats) - 1 - s.Current
	}
}

// add открывает пустой чат в конце списка: его номер на единицу больше
// последнего открытого.
func (s *store) add() int {
	s.Chats = append(s.Chats, &chat{Name: emptyChatName})
	s.Current = len(s.Chats) - 1
	return s.Current
}

// closeActive убирает активный чат; активным становится следующий за ним,
// а если закрыли последний — предыдущий.
func (s *store) closeActive() *chat {
	closed := s.Chats[s.Current]
	s.Chats = append(s.Chats[:s.Current], s.Chats[s.Current+1:]...)
	if len(s.Chats) == 0 {
		s.add()
	} else if s.Current >= len(s.Chats) {
		s.Current = len(s.Chats) - 1
	}
	return closed
}

// skipEmptyDraft не оставляет запуск в пустом черновике, если есть разговоры.
func (s *store) skipEmptyDraft() {
	if len(s.Chats) == 0 || len(s.Chats[s.Current].Msgs) > 0 {
		return
	}
	for i := len(s.Chats) - 1; i >= 0; i-- {
		if len(s.Chats[i].Msgs) > 0 {
			s.Current = i
			return
		}
	}
}

// normalizeSettings подставляет модель и уровень, если в файле их нет или они устарели.
func (s *store) normalizeSettings() {
	m, ok := findModel(s.Model)
	if !ok {
		s.Model = defaultModel
		m, _ = findModel(s.Model)
	}
	known := false
	for _, level := range m.Levels {
		if level == s.Effort {
			known = true
		}
	}
	if !known {
		s.Effort = defaultEffort
	}
}

// emptyChatName — имя чата, в котором ещё ничего не спросили.
const emptyChatName = "new chat"

// sessionLabel — подпись сессии: номер цветом, если вывод идёт в терминал.
func sessionLabel(n int) string {
	label := fmt.Sprintf("[Session %d]", n)
	if !isTTY() {
		return label
	}
	return "\x1b[38;5;214m" + label + "\x1b[39m"
}

// chatTitle называет чат по первой реплике: первая строка, не длиннее 40 знаков.
func chatTitle(text string) string {
	line := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
	if line == "" {
		return "Chat"
	}
	runes := []rune(line)
	if len(runes) > 40 {
		return string(runes[:40]) + "…"
	}
	return line
}

// active возвращает текущий чат.
func (s *store) active() *chat { return s.Chats[s.Current] }

// configPath — файл в каталоге приложения:
// ~/Library/Application Support/dsh-pico на macOS, ~/.config/dsh-pico на Linux.
func configPath(name string) string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "dsh-pico", name)
}

// loadedStore читает историю с диска; если файла нет — один пустой чат.
func loadedStore() *store {
	s := &store{}
	if raw, err := os.ReadFile(configPath("history.json")); err == nil {
		if err := json.Unmarshal(raw, s); err == nil && len(s.Chats) > 0 {
			s.dropNilChats()
			if len(s.Chats) == 0 {
				s.add()
			} else if s.Current < 0 || s.Current >= len(s.Chats) {
				s.Current = 0
			}
			s.normalize()
			return s
		}
		backupHistory()
	}
	s.add()
	s.normalize()
	return s
}

// dropNilChats выбрасывает пустые записи: "chats": [null] иначе роняет
// normalize разыменованием nil.
func (s *store) dropNilChats() {
	kept := s.Chats[:0]
	for _, ch := range s.Chats {
		if ch != nil {
			kept = append(kept, ch)
		}
	}
	s.Chats = kept
}

// backupHistory откладывает нечитаемый history.json рядом с датой в имени:
// иначе следующий save молча затрёт его пустой историей.
func backupHistory() {
	path := configPath("history.json")
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "history: cannot read %s: %v\n", path, err)
		return
	}
	backup := path + ".broken-" + time.Now().Format("20060102-150405")
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "history: %s is unreadable and cannot be backed up: %v\n", path, err)
		return
	}
	fmt.Fprintf(os.Stderr, "history: %s is unreadable, a copy is in %s\n", path, backup)
}

// pruneEmpty убирает пустые черновики, кроме активного: иначе каждый /new
// навсегда оставляет «new chat (0 messages)» в истории и засоряет /list.
func (s *store) pruneEmpty() {
	if len(s.Chats) < 2 {
		return
	}
	kept := make([]*chat, 0, len(s.Chats))
	current := 0
	for i, ch := range s.Chats {
		if i == s.Current {
			current = len(kept)
		} else if len(ch.Msgs) == 0 {
			continue
		}
		kept = append(kept, ch)
	}
	s.Chats = kept
	s.Current = current
}

// save пишет историю атомарно: временный файл рядом, затем rename.
// Ошибку видно в stderr: молча потерять чат хуже, чем шумная строка.
func (s *store) save() {
	s.pruneEmpty()
	path := configPath("history.json")
	if path == "" {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	raw, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	tmp, err := os.CreateTemp(dir, "history-*.tmp")
	if err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		fmt.Fprintln(os.Stderr, "history:", err)
	}
}

func main() {
	enableVirtualTerminal()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	sub := ""
	if len(os.Args) > 1 {
		sub = os.Args[1]
	}
	switch sub {
	case "login":
		if err := signIn(ctx); err != nil {
			fail(err)
		}
	case "logout":
		if err := signOut(); err != nil {
			fail(err)
		}
		fmt.Println("Signed out: the API key is gone.")
	case "render":
		runRender()
	case "help", "-h", "--help":
		usage()
	case "":
		st := loadedStore()
		c, err := credentials(st)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dsh-pico:", err)
		}
		runREPL(ctx, c, st)
	default:
		fmt.Fprintf(os.Stderr, "dsh-pico: unknown command %q\n\n", sub)
		usage()
		os.Exit(2)
	}
}

// usage — что принимает командная строка.
func usage() {
	fmt.Print(`dsh-pico — a minimal DeepSeek terminal agent

  dsh-pico              start the chat
  dsh-pico login        save a DeepSeek API key
  dsh-pico logout       forget the API key
  dsh-pico help         this text

Tools: shell runs here; deepseek_web_search and deepseek_read_url run on DeepSeek's side for flash.
Credentials: a DeepSeek API key from ` + "`dsh-pico login`" + `; nothing else is accepted.
`)
}

// fail печатает ошибку и выходит.
func fail(err error) {
	fmt.Fprintln(os.Stderr, "dsh-pico:", err)
	os.Exit(1)
}

// credentials собирает клиента по ключу API и настройкам сессии.
func credentials(st *store) (*Client, error) {
	key := apiKey()
	if key == "" {
		if _, found, err := readGrant(); err != nil {
			return nil, fmt.Errorf("auth.json: %w", err)
		} else if found {
			return nil, fmt.Errorf("no API key in %s: run `dsh-pico login`", configPath("auth.json"))
		}
		return nil, fmt.Errorf("no API key: run `dsh-pico login`")
	}
	return newClient(key, st.Model, st.Effort), nil
}

// mustClient собирает клиента или останавливает работу.
func mustClient(st *store) *Client {
	c, err := credentials(st)
	if err != nil {
		fail(err)
	}
	return c
}

// turnContext — контекст одного вопроса: свой таймаут, отмена по Ctrl-C.
// Сессионный контекст после Ctrl-C остаётся отменённым, поэтому REPL выходит,
// а не переиспользует его.
func turnContext(session context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), turnBudget)
	stop := context.AfterFunc(session, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// runREPL читает строки и либо выполняет команду, либо спрашивает модель.
func runREPL(session context.Context, c *Client, st *store) {
	fmt.Printf("%s (%s) · /model to change\n", st.Model, st.Effort)
	fmt.Println("/help · /new · /list · /close · /exit")
	// Ctrl-C отменяет session: прерванный ход завершается, история сохраняется,
	// а проверка session.Err() в начале цикла выводит из чата. os.Exit здесь
	// не годится — он убивал бы процесс вместе с незакрытым shell-потомком.
	for {
		if session.Err() != nil {
			return
		}
		line, err := readLine("\n" + sessionLabel(st.Current+1) + " › ")
		if err == errInterrupted {
			// keyCtrlC уже перевёл строку.
			return
		}
		if err != nil && line == "" {
			break
		}
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		switch {
		case text == "/login":
			if err := signIn(session); err != nil {
				fmt.Println("login failed:", err)
				continue
			}
			c = mustClient(st)
			continue
		case text == "/model" || strings.HasPrefix(text, "/model "):
			if modelCommand(strings.TrimSpace(strings.TrimPrefix(text, "/model")), st) && c != nil {
				c = newClient(c.key, st.Model, st.Effort)
			}
			st.save()
			continue
		case isImageCommand(text):
			reference, question := splitImage(text)
			if reference == "" {
				fmt.Println("usage: /image <path|url> [question]")
				continue
			}
			if c == nil {
				fmt.Println("no API key: run /login first")
				continue
			}
			if !modelAcceptsImages(st.Model) {
				fmt.Printf("%s does not take images: /model 1 to switch back\n", st.Model)
				continue
			}
			content, err := userContent(question, []string{reference})
			if err != nil {
				fmt.Println("image:", err)
				continue
			}
			title := question
			if title == "" {
				title = filepath.Base(reference)
			}
			askContent(session, c, st.active(), content, title)
			st.save()
			continue
		case strings.HasPrefix(text, "/"):
			if command(text, st) {
				return
			}
			st.save()
			continue
		}
		if c == nil {
			fmt.Println("no API key: run /login")
			continue
		}
		askContent(session, c, st.active(), text, text)
		st.save()
	}
}

// isImageCommand — "/image" или "/image <ref>", но не "/imagefoo": иначе
// опечатка превращается в путь к файлу "foo".
func isImageCommand(text string) bool {
	return text == "/image" || strings.HasPrefix(text, "/image ")
}

// splitImage разбирает "/image <ref> [question]".
func splitImage(text string) (reference, question string) {
	rest := strings.TrimSpace(strings.TrimPrefix(text, "/image"))
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", ""
	}
	reference = fields[0]
	question = strings.TrimSpace(strings.TrimPrefix(rest, reference))
	return reference, question
}

// modelAcceptsImages — модель понимает картинки.
func modelAcceptsImages(id string) bool {
	m, ok := findModel(id)
	return ok && m.Images
}

// modelCommand показывает и меняет модель и уровень размышлений:
// /model · /model 2 · /model deepseek-v4-pro · /model effort max.
// Возвращает true, когда настройки поменялись.
func modelCommand(rest string, st *store) bool {
	fields := strings.Fields(rest)
	current, _ := findModel(st.Model)
	if len(fields) == 0 {
		for i, m := range models {
			mark := " "
			if m.ID == st.Model {
				mark = "*"
			}
			note := ""
			if !m.Images {
				note = " (text only)"
			}
			fmt.Printf("%s %d. %s — %s%s\n", mark, i+1, m.ID, m.Name, note)
		}
		fmt.Printf("  effort: %s (%s)\n", st.Effort, strings.Join(current.Levels, ", "))
		fmt.Println("  /model <n|id> · /model effort <level>")
		return false
	}
	if fields[0] == "effort" {
		if len(fields) < 2 {
			fmt.Printf("effort: %s (%s)\n", st.Effort, strings.Join(current.Levels, ", "))
			return false
		}
		for _, level := range current.Levels {
			if level == fields[1] {
				st.Effort = level
				fmt.Printf("model: %s · effort: %s\n", st.Model, st.Effort)
				return true
			}
		}
		fmt.Printf("unknown level %q, try: %s\n", fields[1], strings.Join(current.Levels, ", "))
		return false
	}
	chosen, ok := findModel(fields[0])
	if !ok {
		if n, err := strconv.Atoi(fields[0]); err == nil && n >= 1 && n <= len(models) {
			chosen, ok = models[n-1], true
		}
	}
	if !ok {
		fmt.Println("unknown model, try /model for the list")
		return false
	}
	st.Model = chosen.ID
	fmt.Printf("model: %s · effort: %s\n", st.Model, st.Effort)
	return true
}

// command выполняет слэш-команду. Возвращает true, когда пора выходить.
func command(text string, st *store) bool {
	parts := strings.Fields(text)
	switch parts[0] {
	case "/quit", "/exit", "/q":
		return true
	case "/new":
		st.add()
	case "/close":
		ch := st.active()
		if len(ch.Msgs) > 0 {
			answer, err := readLine(fmt.Sprintf("close [Session %d] · %s (%d messages)? [y/N] ", st.Current+1, ch.Name, len(ch.Msgs)))
			if err != nil || !isYes(answer) {
				fmt.Println("kept")
				return false
			}
		}
		number := st.Current + 1
		closed := st.closeActive()
		fmt.Printf("closed [Session %d] · %s\n", number, closed.Name)
	case "/list":
		for i, ch := range st.Chats {
			mark := " "
			if i == st.Current {
				mark = "*"
			}
			fmt.Printf("%s %s %s (%d messages)\n", mark, sessionLabel(i+1), ch.Name, len(ch.Msgs))
		}
		fmt.Println("  /session N · switch to it · /close · close the active one")
	case "/session":
		if len(parts) < 2 {
			fmt.Println("a number is needed: /session 2")
			return false
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil {
			fmt.Println("a number is needed: /session 2")
			return false
		}
		if n < 1 || n > len(st.Chats) {
			fmt.Println("no such session")
			return false
		}
		st.Current = n - 1
		fmt.Printf("active: [Session %d] · %s\n", n, st.active().Name)
	case "/help":
		helpText()
	default:
		fmt.Println("unknown command, try /help")
	}
	return false
}

// isYes — согласие в ответ на подтверждение.
func isYes(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes", "да", "д":
		return true
	}
	return false
}

// helpText печатает команды с пояснениями: что делает каждая.
func helpText() {
	for _, c := range []struct{ name, about string }{
		{"/new", "start another session"},
		{"/list", "sessions, their numbers and message counts"},
		{"/session N", "switch to session N"},
		{"/close", "close the current session (asks first if it has messages)"},
		{"/model", "model and reasoning level: /model 2, /model effort max"},
		{"/image <path|url> [q]", "attach a picture to the question"},
		{"/login", "save a DeepSeek API key"},
		{"/help", "this list"},
		{"/exit", "leave the chat (also /quit, /q, Ctrl-C)"},
	} {
		fmt.Printf("  %-22s %s\n", c.name, c.about)
	}
}

// turnSpacing решает, где печатать пустую строку в выводе хода: одна перед
// первым блоком и одна на каждой смене «текст ↔ заметка». Внутри блока и
// между заметками подряд пустых строк нет.
type turnSpacing struct {
	started   bool // что-то уже напечатано в этом ходе
	textShown bool // с последней заметки печатался текст
	afterNote bool // последним был вывод заметки
}

// beforeText — нужна ли пустая строка перед очередным куском текста.
func (s *turnSpacing) beforeText() bool {
	blank := false
	switch {
	case !s.started:
		blank, s.started = true, true
	case s.afterNote:
		blank, s.afterNote = true, false
	}
	s.textShown = true
	return blank
}

// beforeNote — нужна ли пустая строка перед заметкой об инструменте.
func (s *turnSpacing) beforeNote() bool {
	blank := false
	switch {
	case s.textShown:
		blank, s.textShown = true, false
	case !s.started:
		blank, s.started = true, true
	}
	s.afterNote = true
	return blank
}

// logError дописывает строку об ошибке в errors.log рядом с историей: ошибки
// видны только в stderr, который терминал не сохраняет, и по горячим следам
// сбой потом не разобрать. Молчаливая неудача журнала разговору не мешает.
func logError(err error) {
	path := configPath("errors.log")
	if path == "" {
		return
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
		return
	}
	f, openErr := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if openErr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), oneLine(err.Error()))
}

// askContent отправляет одно сообщение и печатает ответ с активностью инструментов.
// waitText — сколько длится молчание, словами: «45 с», «2 мин 10 с».
func waitText(d time.Duration) string {
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%d с", secs)
	}
	return fmt.Sprintf("%d мин %d с", secs/60, secs%60)
}

func askContent(session context.Context, c *Client, ch *chat, content any, title string) {
	ctx, cancel := turnContext(session)
	defer cancel()

	spacing := &turnSpacing{}
	ch.LastUsage = tokenUsage{}
	ind := newIndicator()
	defer ind.finish()
	render := newRenderer()
	stages := &stage{}
	// Связь барахлит чаще, чем хочется: видно, что запрос повторяется, а не
	// что программа зависла. Строка идёт в stderr, как и прочие сбои хода.
	c.onRetry = func(next, total int, err error) {
		ind.finish()
		fmt.Fprintf(os.Stderr, "сеть не ответила: %s — повторяю %d/%d\n", oneLine(err.Error()), next, total)
	}
	// Поток может замолчать на минуты: без этой строки ход неотличим от
	// зависшей программы, и человек не знает, ждать ему или жать Ctrl+C.
	c.onWait = func(idle time.Duration) {
		ind.finish()
		if render != nil {
			render.Flush()
		}
		fmt.Println(noteLine("сервер молчит " + waitText(idle) + ": ответ ещё не пришёл"))
	}
	write := func(delta string) {
		ind.finish()
		if spacing.beforeText() {
			fmt.Println()
		}
		if render != nil {
			render.Write(delta)
			return
		}
		fmt.Print(delta)
	}
	err := runTurn(ctx, c, ch, content, title, write,
		func(note string) {
			ind.finish()
			// Текст ответа копится до перевода строки: без сброса заметка
			// об инструменте печаталась бы раньше текста, который её вызвал.
			if render != nil {
				render.Flush()
			}
			if spacing.beforeNote() {
				fmt.Println()
			}
			fmt.Println(noteLine(note))
		},
		func(chunk string) {
			text := stages.push(chunk)
			if os.Getenv("DSH_DEBUG") != "" && text != "" {
				fmt.Fprintf(os.Stderr, "[stage] %q\n", text)
			}
			ind.setStatus(text)
		},
	)
	ind.finish()
	if render != nil {
		render.Flush()
	}
	// Свою пустую строку в конце не печатаем: приглашение следующего вопроса
	// само начинается с перевода строки, иначе их выходит две.
	if os.Getenv("DSH_DEBUG") != "" {
		u := ch.LastUsage
		fmt.Printf("[tokens] prompt=%d cache_hit=%d cache_miss=%d completion=%d\n",
			u.PromptTokens, u.PromptCacheHitTokens, u.PromptCacheMissTokens, u.CompletionTokens)
	}
	if err != nil && session.Err() == nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		// stderr терминала не сохраняется, а разбирать такие сбои потом нечем.
		logError(err)
	}
}

// runRender — служебная команда: прогнать Markdown из stdin через рендер.
func runRender() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	r := &renderer{}
	for in.Scan() {
		r.Write(in.Text() + "\n")
	}
	r.Flush()
	if err := in.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
	}
}
