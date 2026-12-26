package main

// tools.go — the tools of a turn: DeepSeek runs the web search and the page
// reading on its side, this client runs the shell. The model decides when to
// search or read; no tool message and no extra round is spent on it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	historyBudget = 2400000 // сколько байт истории уходит в один запрос
	maxSteps      = 24      // вызовов модели с инструментами; итоговый запрос — сверх лимита
	shellTimeout  = 120 * time.Second
	maxShell      = 300   // потолок команды: ход живёт 10 минут, а не одну команду
	shellHead     = 12000 // байт начала вывода shell, которые видит модель
	shellTail     = 6000  // байт конца вывода: там обычно и лежит ошибка
	maxOutput     = 60000 // потолок вывода, который модель может попросить на вызов
)

// serverTools — инструменты, которые исполняет DeepSeek: поиск в интернете и
// чтение страниц. Клиент их не запускает и шага модели на них не тратит, но
// объявить обязан: без записи в списке модель их не получит.
func serverTools() []map[string]any {
	return []map[string]any{
		{"type": "deepseek_web_search"},
		{"type": "deepseek_read_url"},
	}
}

// toolDefs — инструменты, которые исполняем мы.
func toolDefs() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "shell",
				"description": "Run a shell command on the user's machine and return its combined output. Use it for files, git, builds and anything the terminal can do. Calls you ask for in one answer run at the same time, so ask for everything you need at once when the commands do not depend on each other.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "Command line, executed with " + shellName + " in the working directory.",
						},
						"timeout_seconds": map[string]any{
							"type":        "integer",
							"description": "Kill the command after this many seconds. Default 120, at most 300.",
						},
						"max_output_bytes": map[string]any{
							"type":        "integer",
							"description": "How much output to keep, in bytes: two thirds from the start, the rest from the end. Default 18000, at most 60000.",
						},
						"workdir": map[string]any{
							"type":        "string",
							"description": "Directory to run in. Use it instead of prefixing the command with cd.",
						},
						"env": map[string]any{
							"type":        "object",
							"description": "Extra environment variables for this command, as name to value.",
						},
						"stdin": map[string]any{
							"type":        "string",
							"description": "Text to feed the command on standard input, instead of a heredoc or an echo pipe.",
						},
					},
					"required": []string{"command"},
				},
			},
		},
	}
}

// execTool выполняет вызов инструмента и возвращает текст результата.
// Ошибки не прерывают разговор: модель получает их как обычный результат.
func execTool(ctx context.Context, call ToolCall) string {
	switch call.Function.Name {
	case "shell":
		var args struct {
			Command        string            `json:"command"`
			TimeoutSeconds int               `json:"timeout_seconds"`
			Workdir        string            `json:"workdir"`
			Env            map[string]string `json:"env"`
			Stdin          string            `json:"stdin"`
			MaxBytes       int               `json:"max_output_bytes"`
		}
		if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
			return "bad arguments: " + err.Error()
		}
		return runShellIn(ctx, shellSpec{
			Command:  args.Command,
			Workdir:  args.Workdir,
			Env:      args.Env,
			Stdin:    args.Stdin,
			Timeout:  args.TimeoutSeconds,
			MaxBytes: args.MaxBytes,
		})

	default:
		return "unknown tool: " + call.Function.Name
	}
}

// execTools выполняет вызовы одного ответа модели одновременно: команды из
// одного ответа независимы по её замыслу, и ждать их по очереди незачем.
// Результаты возвращаются в порядке вызовов — история должна повторять ответ.
func execTools(ctx context.Context, calls []ToolCall) []string {
	out := make([]string, len(calls))
	if len(calls) == 1 {
		out[0] = execTool(ctx, calls[0])
		return out
	}
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(i int, call ToolCall) {
			defer wg.Done()
			out[i] = execTool(ctx, call)
		}(i, call)
	}
	wg.Wait()
	return out
}

// shellSpec — что модель попросила выполнить: сама команда и то, что ей нужно
// для работы, — каталог, переменные окружения, текст на вход. Без этих полей
// модель выкручивается через cd, export и heredoc, а они по-разному выглядят
// в bash и в powershell.
type shellSpec struct {
	Command  string
	Workdir  string
	Env      map[string]string
	Stdin    string
	Timeout  int
	MaxBytes int // сколько байт вывода оставить; 0 — обычные лимиты
}

// runShell — команда в текущем каталоге: короткий вид runShellIn для кода и
// тестов, которым каталог и окружение не нужны.
func runShell(ctx context.Context, command string, timeoutSeconds int) string {
	return runShellIn(ctx, shellSpec{Command: command, Timeout: timeoutSeconds})
}

// runShellIn запускает команду системной оболочкой (bash -lc на Unix,
// powershell на Windows) и отдаёт объединённый вывод. Команда живёт в своей
// группе процессов, поэтому по таймауту гибнет вместе с потомками, а не
// оставляет их держать пайп.
func runShellIn(ctx context.Context, spec shellSpec) string {
	if strings.TrimSpace(spec.Command) == "" {
		return "bad arguments: command is empty"
	}
	if spec.Workdir != "" {
		// Каталог проверяем сами: иначе модель получает невнятный ответ
		// оболочки вместо «такого каталога нет».
		info, err := os.Stat(spec.Workdir)
		if err != nil {
			return "bad arguments: workdir: " + err.Error()
		}
		if !info.IsDir() {
			return "bad arguments: workdir is not a directory: " + spec.Workdir
		}
	}
	seconds := spec.Timeout
	if seconds <= 0 {
		seconds = int(shellTimeout / time.Second)
	}
	if seconds > maxShell {
		seconds = maxShell
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()

	cmd := shellCommand(spec.Command)
	cmd.WaitDelay = 5 * time.Second
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	if len(spec.Env) > 0 {
		cmd.Env = mergeEnv(spec.Env)
	}
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}
	head, tail := shellHead, shellTail
	if spec.MaxBytes > 0 {
		head, tail = outputSplit(spec.MaxBytes)
	}
	out := &cappedBuffer{headMax: head, tailMax: tail}
	cmd.Stdout = out
	cmd.Stderr = out
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return "failed to start: " + err.Error()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var err error
	timedOut := false
	select {
	case err = <-done:
	case <-ctx.Done():
		timedOut = true
		killTree(cmd)
		<-done
	}

	text := tidyOutput(out.String())
	outcome := ""
	switch {
	case timedOut && errors.Is(ctx.Err(), context.DeadlineExceeded):
		outcome = fmt.Sprintf("timed out after %d s", seconds)
	case timedOut:
		outcome = "cancelled"
	case err != nil:
		outcome = err.Error()
	}
	if outcome == "" {
		if strings.TrimSpace(text) == "" {
			return "[no output]"
		}
		return text
	}
	return shellSummary(outcome, out.size, time.Since(started)) + "\n" + text
}

// envPairs переводит переменные в вид KEY=VALUE, по порядку: одинаковый
// запрос должен давать одинаковую команду.
func envPairs(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, len(keys))
	for i, key := range keys {
		pairs[i] = key + "=" + env[key]
	}
	return pairs
}

// mergeEnv собирает окружение команды: наш env заменяет одноимённые
// переменные хоста, а не дописывается второй копией. Две копии одного ключа
// оставляют выбор победителя libc, и переопределение молча не срабатывает.
func mergeEnv(extra map[string]string) []string {
	inherited := os.Environ()
	out := make([]string, 0, len(inherited)+len(extra))
	for _, pair := range inherited {
		key, _, ok := strings.Cut(pair, "=")
		if ok {
			// Windows не различает регистр в именах переменных, поэтому
			// сравниваем без него на всех платформах.
			if _, replaced := lookupFold(extra, key); replaced {
				continue
			}
		}
		out = append(out, pair)
	}
	return append(out, envPairs(extra)...)
}

// lookupFold ищет ключ в карте без учёта регистра.
func lookupFold(env map[string]string, key string) (string, bool) {
	if value, ok := env[key]; ok {
		return value, true
	}
	for name, value := range env {
		if strings.EqualFold(name, key) {
			return value, true
		}
	}
	return "", false
}

// outputSplit делит запрошенный моделью объём вывода: две трети — начало,
// треть — конец, где обычно лежит ошибка.
func outputSplit(total int) (int, int) {
	if total > maxOutput {
		total = maxOutput
	}
	if total < 1000 {
		total = 1000
	}
	head := total * 2 / 3
	return head, total - head
}

// shellSummary — чем кончилась команда: код выхода, сколько она заняла и
// сколько байт напечатала. Стоит первой строкой только там, где что-то пошло
// не так: успешный вывод шапка бы только засоряла.
func shellSummary(outcome string, size int, elapsed time.Duration) string {
	return fmt.Sprintf("[%s · %s · %s]", outcome, byteText(size), elapsed.Round(100*time.Millisecond))
}

// byteText — размер вывода словами: «512 B», «24.0 KB», «3.1 MB».
func byteText(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
}

// tidyOutput готовит вывод к отправке модели: без escape-последовательностей
// и без сотни одинаковых строк подряд, которые раздувают ответ и ничего к
// нему не добавляют.
func tidyOutput(text string) string {
	text = stripAnsi(text)
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i
		for j+1 < len(lines) && lines[j+1] == lines[i] {
			j++
		}
		if n := j - i + 1; n >= 4 && strings.TrimSpace(lines[i]) != "" {
			out = append(out, fmt.Sprintf("%s … (×%d)", lines[i], n))
		} else {
			out = append(out, lines[i:j+1]...)
		}
		i = j + 1
	}
	return strings.Join(out, "\n")
}

// cappedBuffer держит начало и конец вывода в пределах лимита: команда,
// печатающая без остановки, не съедает память, а её конец — где обычно и
// лежит ошибка — остаётся виден модели. Write всегда отчитывается об успехе,
// иначе os/exec оборвёт чтение и команда получит SIGPIPE.
type cappedBuffer struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	headMax int
	tailMax int
	size    int // сколько байт напечатала команда целиком
	cut     bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	written := len(p)
	b.size += written
	if room := b.headMax - len(b.head); room > 0 {
		n := len(p)
		if n > room {
			n = room
		}
		b.head = append(b.head, p[:n]...)
		p = p[n:]
	}
	if len(p) > 0 {
		b.cut = true
		b.tail = append(b.tail, p...)
		if over := len(b.tail) - b.tailMax; over > 0 {
			b.tail = append(b.tail[:0], b.tail[over:]...)
		}
	}
	return written, nil
}

// String собирает то, что увидит модель: начало, пометка обреза и конец.
func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.cut {
		return string(b.head)
	}
	return string(b.head) + "\n… output cut in the middle …\n" + string(b.tail)
}

// trimHistory оставляет хвост истории в пределах бюджета и режет только
// по границе хода, чтобы assistant с tool_calls не остался без ответов.
func trimHistory(msgs []Message) []Message {
	total, cut := 0, 0
	for i := len(msgs) - 1; i >= 0; i-- {
		total += messageSize(msgs[i])
		if total <= historyBudget || i == 0 {
			continue
		}
		for cut = i; cut < len(msgs) && msgs[cut].Role != "user"; cut++ {
		}
		break
	}
	if cut == 0 || cut >= len(msgs) {
		return msgs
	}
	return msgs[cut:]
}

// messageSize — грубая оценка размера реплики в байтах.
func messageSize(m Message) int {
	size := len(m.Role) + len(m.ToolCallID) + len(m.ReasoningContent) +
		contentSize(m.Content) + len(m.ServerToolCalls)
	for _, call := range m.ToolCalls {
		size += len(call.Function.Name) + len(call.Function.Arguments)
	}
	return size
}

// contentSize считает content и в том виде, в каком он собран в памяти
// ([]contentPart), и в том, в каком его вернул json.Unmarshal после
// перезапуска ([]any из map): иначе картинки из history.json перестают
// попадать в бюджет и история с ними не режется вовсе.
func contentSize(v any) int {
	switch part := v.(type) {
	case string:
		return len(part)
	case []contentPart:
		total := 0
		for _, p := range part {
			total += len(p.Text)
			if p.ImageURL != nil {
				total += len(p.ImageURL.URL)
			}
		}
		return total
	case []any:
		total := 0
		for _, item := range part {
			total += contentSize(item)
		}
		return total
	case map[string]any:
		total := 0
		if text, ok := part["text"].(string); ok {
			total += len(text)
		}
		if img, ok := part["image_url"].(map[string]any); ok {
			if url, ok := img["url"].(string); ok {
				total += len(url)
			}
		}
		return total
	}
	return 0
}

// stripToolMarkup убирает служебную разметку вызова, которую модель печатает
// текстом, когда инструменты в запросе недоступны: всё от первого маркера.
func stripToolMarkup(text string) string {
	if i := strings.Index(text, "<｜"); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}

// toolNote — строка о вызове для человека: имя инструмента и его аргумент
// целиком. Ничего не обрезаем: человек должен видеть, что именно выполнится.
func toolNote(call ToolCall) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(call.Function.Arguments), &args)
	for _, key := range []string{"command"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			return call.Function.Name + ": " + v
		}
	}
	return call.Function.Name
}

// serverNote — строка о серверном вызове: что искали или какую страницу читали.
// Имя инструмента берём из action: API помечает и поиск, и чтение страницы
// одним типом deepseek_web_search, а различает их action.type.
func serverNote(call serverCall) string {
	switch call.Action.Type {
	case "search":
		if len(call.Action.Queries) > 0 {
			return "search: " + strings.Join(call.Action.Queries, " · ")
		}
	case "read_link", "open_page":
		if call.Action.URL != "" {
			return "read: " + call.Action.URL
		}
	}
	if call.Page != nil && call.Page.URL != "" {
		return "read: " + call.Page.URL
	}
	if call.Type != "" {
		return call.Type
	}
	return "web"
}

// stage — последняя законченная мысль модели: из неё собирается строка этапа.
// Хвост размышлений не показываем: этап — это целая фраза.
type stage struct {
	raw      []byte // неполная UTF-8 последовательность с конца прошлого куска
	sentence []rune
	last     string
}

// push добавляет кусок размышлений и возвращает последнюю законченную фразу.
// Кусок может разрезать символ или прийти без конца фразы — копим и ждём.
func (s *stage) push(delta string) string {
	s.raw = append(s.raw, delta...)
	for len(s.raw) > 0 {
		r, size := utf8.DecodeRune(s.raw)
		if r == utf8.RuneError && size <= 1 {
			break // символ разрезан между кусками: дочитаем следующим
		}
		s.raw = s.raw[size:]
		s.sentence = append(s.sentence, r)
		switch r {
		case '.', '!', '?', '\n', '。', '！', '？':
			// Совсем короткие обрывки («OK.») этапом не считаем.
			if len(s.sentence) >= 40 {
				s.last = clip(stageLine(string(s.sentence)), 64)
			}
			s.sentence = s.sentence[:0]
		}
		if len(s.sentence) > 2000 {
			// Фраза без точки: не копим её бесконечно.
			s.sentence = s.sentence[:0]
		}
	}
	return s.last
}

// stageLine — одна строка без управляющих символов: этап печатается в статусе,
// и перевод строки или ESC от модели не должны перерисовывать экран.
func stageLine(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, strings.TrimSpace(text))
}

// modelClient — то, что ходу нужно от клиента: запрос с инструментами и
// итоговый без них. Интерфейс, чтобы ход проверялся без сети.
type modelClient interface {
	Stream(ctx context.Context, msgs []Message, onDelta, onServer, onReasoning func(string)) (*reply, error)
	StreamPlain(ctx context.Context, msgs []Message, onDelta func(string)) (*reply, error)
}

// runTurn проводит один вопрос целиком: модель, вызовы инструментов, ответ.
// onDelta получает текст по мере генерации, onTool — строку о каждом вызове,
// onReasoning — куски размышлений для строки статуса.
// Ошибка запроса откатывает ход целиком, чтобы история осталась валидной;
// отказ проверки контента ход не откатывает — сделанное остаётся в истории;
// сбой запроса об итоге оставляет сделанное и закрывает ход текстом.
func runTurn(ctx context.Context, c modelClient, ch *chat, content any, title string, onDelta, onTool, onReasoning func(string)) error {
	if len(ch.Msgs) == 0 {
		ch.Name = chatTitle(title)
	}
	start := len(ch.Msgs)
	// Дата идёт перед вопросом: API принимает latest_reminder только
	// непосредственно перед сообщением пользователя, иначе 400.
	ch.Msgs = append(ch.Msgs, reminderMessage(), Message{Role: "user", Content: content})
	// Модель изредка заканчивает ответ без текста и без вызовов; пустую реплику
	// в историю не пишем, а просим ответ второй раз. Повтор — один на ход.
	retried := false
	// Оборванный ответ дописываем один раз за ход: модель замолкает на
	// полуслове, пообещав действие, и сама уже не вернётся к нему.
	nudged := false
	nudge := func() {
		nudged = true
		ch.Msgs = append(ch.Msgs, Message{Role: "user", Content: continueText})
		if onDelta != nil {
			onDelta(continueNote)
		}
	}

	for step := 0; step < maxSteps; step++ {
		rep, err := c.Stream(ctx, trimHistory(ch.Msgs), onDelta, onTool, onReasoning)
		if rep != nil {
			ch.LastUsage = rep.Usage
		}
		if err != nil {
			if errors.Is(err, errRefused) {
				closeRefusedTurn(ch)
				return err
			}
			// Оборванный ответ не выбрасываем: текст, который пришёл, важнее
			// ровной истории, а неполные вызовы в историю не годятся.
			if errors.Is(err, errCutOff) && len(rep.Calls) == 0 && strings.TrimSpace(rep.Text) != "" {
				ch.Msgs = append(ch.Msgs, Message{Role: "assistant", Content: rep.Text, ReasoningContent: rep.Reasoning})
				if !nudged {
					nudge()
					continue
				}
				if onDelta != nil {
					onDelta(cutOffNote)
				}
				return nil
			}
			ch.Msgs = ch.Msgs[:start]
			return err
		}
		if rep.Title != "" && rep.Title != ch.Name {
			ch.Name = rep.Title // имя беседы от сервера
		}
		if len(rep.Calls) == 0 && strings.TrimSpace(rep.Text) == "" {
			if !retried {
				retried = true
				continue
			}
			if onDelta != nil {
				onDelta(emptyAnswerText)
			}
			ch.Msgs = append(ch.Msgs, Message{Role: "assistant", Content: emptyAnswerText, ReasoningContent: rep.Reasoning})
			return nil
		}
		ch.Msgs = append(ch.Msgs, Message{
			Role:             "assistant",
			Content:          rep.Text,
			ReasoningContent: rep.Reasoning,
			ToolCalls:        rep.Calls,
			ServerToolCalls:  rep.ServerToolCalls,
		})
		if len(rep.Calls) == 0 {
			// Ответ кончился на полуслове — «проверяю, на что это похоже,
			// по вебу» — или обещанием шага, которого не было: «Смотрю, что
			// она про него говорит.» Модель сама к обещанному не вернётся.
			if !nudged && (unfinished(rep.Text) || announcedAction(rep.Text)) {
				nudge()
				continue
			}
			return nil
		}
		for _, call := range rep.Calls {
			if onTool != nil {
				onTool(toolNote(call))
			}
		}
		results := execTools(ctx, rep.Calls)
		for i, call := range rep.Calls {
			ch.Msgs = append(ch.Msgs, Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    results[i],
			})
		}
	}
	// Шаги кончились: просим итог без инструментов. Просьба уходит отдельной
	// репликой в копию истории и в чат не попадает; сделанное остаётся
	// в истории, поэтому следующий вопрос продолжает с этого места.
	if onTool != nil {
		onTool(fmt.Sprintf("tool limit %d reached, asking for a summary", maxSteps))
	}
	rep, err := c.StreamPlain(ctx, summaryRequest(trimHistory(ch.Msgs)), nil)
	if err != nil {
		// Итог не пришёл: закрываем ход assistant-репликой, чтобы история
		// не обрывалась на ответах инструментов. Пользователю — только ошибка.
		note := limitReachedText(maxSteps)
		if errors.Is(err, errRefused) {
			note = refusalText
		}
		ch.Msgs = append(ch.Msgs, Message{Role: "assistant", Content: note})
		return err
	}
	ch.LastUsage = rep.Usage
	text := stripToolMarkup(rep.Text)
	if text == "" {
		// Модель промолчала — говорим сами: ход должен заканчиваться словами,
		// а не ошибкой, чтобы разговор можно было продолжить.
		text = limitReachedText(maxSteps)
	}
	if onDelta != nil {
		onDelta(text)
	}
	ch.Msgs = append(ch.Msgs, Message{
		Role:             "assistant",
		Content:          text,
		ReasoningContent: rep.Reasoning,
	})
	return nil
}

// closeRefusedTurn закрывает ход, оборванный отказом проверки контента:
// история не откатывается, но не должна остаться на ответах инструментов,
// поэтому за ними ставится assistant-реплика. Текст ответа, который успел
// напечататься, сюда не попадает: показывать его как ответ нельзя.
func closeRefusedTurn(ch *chat) {
	if n := len(ch.Msgs); n > 0 && ch.Msgs[n-1].Role == "tool" {
		ch.Msgs = append(ch.Msgs, Message{Role: "assistant", Content: refusalText})
	}
}

// refusalText — чем закрывается ход, если ответ заблокировала проверка.
const refusalText = "The answer was blocked by the content check."

// cutOffNote — пометка к оборванному ответу: текст сохранён, но он неполный.
const cutOffNote = "\n\n_(the answer ends here: the stream was cut off)_"

// emptyAnswerText — что сказать, если модель промолчала дважды подряд.
const emptyAnswerText = "The model returned an empty answer: ask again, or say «continue»."

// continueText — просьба дописать оборванный ответ. Уходит в историю обычной
// репликой пользователя: модель должна видеть, с какого места продолжает.
const continueText = "Your answer broke off before it was finished. Continue from the exact " +
	"point where it stopped and do what you said you were about to do."

// continueNote — что видит человек, когда ответ дописывается.
const continueNote = "\n\n_(the answer broke off here: asking the model to go on)_"

// unfinished — ответ оборвался: он не кончается знаком конца предложения.
// «Проверяю, на что похож этот отпечаток, по вебу» — модель пообещала
// действие и замолчала, не вызвав инструмент. Закрытый блок кода или
// закрывающая кавычка ответ законченным не портят.
func unfinished(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || strings.HasSuffix(t, "```") {
		return false
	}
	t = strings.TrimRight(t, "\"')]}»”’")
	if t == "" {
		return false
	}
	runes := []rune(t)
	last := runes[len(runes)-1]
	if strings.ContainsRune(".!?。！？", last) {
		return false
	}
	// Короткий ответ без точки — обычное дело («ok», «готово»), и просить
	// продолжить его незачем. Двоеточие и многоточие — другое: за ними
	// модель собиралась что-то сказать.
	if last == ':' || last == '…' {
		return true
	}
	return len(runes) >= 20
}

// actionLeads — с чего начинается фраза, которая обещает шаг: модель
// говорит, что сейчас сделает, и заканчивает ход, не сделав.
var actionLeads = []string{
	"смотрю", "проверяю", "ищу", "открываю", "перехожу", "запускаю",
	"копаю", "собираю", "продолжаю", "посмотрю", "проверю", "гляну",
	"let me", "i'll", "i will", "checking", "looking", "searching", "fetching",
}

// discourseLeads — вводные слова, за которыми идёт само обещание: «Итак,
// проверяю…», «Отлично, смотрю…». Их срезаем перед проверкой.
var discourseLeads = []string{
	"итак", "отлично", "хорошо", "ладно", "теперь", "дальше", "и", "so", "ok", "okay", "and", "then", "now",
}

// announcedAction — ответ кончается обещанием действия, хотя инструмент так
// и не был вызван: «Смотрю, что она про него говорит.» Точка в конце тут не
// значит, что ответ закончен, — работа только обещана.
func announcedAction(text string) bool {
	last := strings.ToLower(lastSentence(text))
	if last == "" {
		return false
	}
	for _, lead := range discourseLeads {
		last = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(last), lead))
		last = strings.TrimSpace(strings.TrimLeft(last, ",—–-:"))
	}
	for _, lead := range actionLeads {
		if strings.HasPrefix(last, lead) {
			return true
		}
	}
	return false
}

// lastSentence — последняя фраза ответа без хвостовой пунктуации и кавычек.
func lastSentence(text string) string {
	t := strings.TrimSpace(text)
	t = strings.TrimRight(t, " \t\n.!?。！？…\"'»”’)")
	if i := strings.LastIndexAny(t, ".!?。！？…\n"); i >= 0 {
		t = t[i+1:]
	}
	return strings.TrimSpace(strings.TrimLeft(t, " \t\"'«„(“[("))
}

// toolBudgetNote — просьба об итоге, когда шаги на инструменты кончились.
const toolBudgetNote = "The tool budget for this question is used up: tools are no longer available. " +
	"Say briefly what you found and did, what is still unclear, and what the next step is."

// summaryRequest — история плюс просьба об итоге; исходный срез не меняется.
func summaryRequest(msgs []Message) []Message {
	out := make([]Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	return append(out, Message{Role: "user", Content: toolBudgetNote})
}

// limitReachedText — что сказать человеку, если модель не ответила сама.
func limitReachedText(steps int) string {
	return fmt.Sprintf("Stopped after %d tool rounds: say «continue» to go on from here.", steps)
}
