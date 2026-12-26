package main

// client.go — every call we make to DeepSeek: chat completions with streaming,
// the server-side web tools the model calls itself, and pictures sent as image
// parts. Every request carries the API key from `dsh-pico login` in the
// Authorization header.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const apiBase = "https://api.deepseek.com"

// Сетевой сбой до первого байта ответа ход не губит: запрос повторяется с
// паузой 1, 2 с. Так теряются не «неверные» запросы, а случайные — таймаут
// рукопожатия TLS, сброс соединения, пустой ответ прокси. Обрыв уже в потоке
// не повторяется: часть ответа могла уйти на экран, и повтор склеил бы её.
const (
	requestAttempts = 3
	retryDelay      = time.Second
)

// Message — одна реплика в том виде, в каком её ждёт Chat Completions.
// Content — строка или массив частей (текст и картинки) у пользователя.
// У assistant с вызовами инструментов есть tool_calls, у ответа инструмента — tool_call_id.
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// ReasoningContent — размышления ассистента. При наличии tools API требует
	// возвращать их в каждом следующем запросе, иначе 400.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// ServerToolCalls — шаги поиска и чтения страниц, которые исполнил DeepSeek.
	// API требует отдавать их обратно без изменений: в signature лежит текст
	// прочитанной страницы, и без него страницы пропадают из контекста.
	ServerToolCalls json.RawMessage `json:"server_tool_calls,omitempty"`
}

// ToolCall — вызов инструмента моделью.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall — имя инструмента и его аргументы строкой JSON.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Client держит ключ API, модель, уровень размышлений и HTTP-клиент.
type Client struct {
	key    string
	model  string
	effort string
	http   *http.Client
	// base — адрес API: в тестах подменяется на httptest-сервер.
	base string
	// delay — пауза перед первым повтором, дальше она удваивается.
	delay time.Duration
	// onRetry зовётся перед повтором, чтобы человек видел, что связь не с
	// первого раза; nil — повторы молчаливые.
	onRetry func(next, total int, err error)
	// onWait зовётся, пока поток молчит: сколько секунд уже нет данных.
	// Без него зависший ход выглядит как остановившаяся программа.
	onWait func(time.Duration)
}

// newClient собирает клиента; без ключа его собирать незачем.
func newClient(key, model, effort string) *Client {
	return &Client{key: key, model: model, effort: effort, http: &http.Client{Timeout: 10 * time.Minute}, base: apiBase, delay: retryDelay}
}

// auth подписывает запрос ключом API.
func (c *Client) auth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.key)
}

// authError объясняет отказ по учётным данным одинаково для всех вызовов.
func (c *Client) authError(status int, body string) error {
	if status == http.StatusUnauthorized {
		return fmt.Errorf("API key rejected, run `dsh-pico login` again: %s", body)
	}
	return fmt.Errorf("HTTP %d: %s", status, body)
}

// streamChunk — кусок SSE-потока: текст ответа и накопленные вызовы инструментов.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Title            string `json:"title"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			// ServerToolCalls — шаги инструментов, которые исполняет DeepSeek:
			// поиск и чтение страниц. Приходят целым блоком, а не по кускам,
			// и уходят обратно в историю байт в байт.
			ServerToolCalls json.RawMessage `json:"server_tool_calls"`
			// Refusal — отказ проверки контента: перечисляет заблокированные
			// картинки и приходит в последнем куске.
			Refusal string `json:"refusal"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *tokenUsage `json:"usage"`
}

// tokenUsage — расход токенов; поля cache_* показывают попадание в KV-кэш.
type tokenUsage struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
}

// reply — всё, что вернул один запрос к модели.
type reply struct {
	Text            string
	Title           string
	Reasoning       string
	Calls           []ToolCall
	ServerToolCalls json.RawMessage
	Usage           tokenUsage
}

// Stream отправляет историю и возвращает ответ: текст, размышления, вызовы.
// Текст по мере поступления уходит в onDelta, каждый новый серверный вызов —
// в onServer, куски размышлений — в onReasoning (любой может быть nil).
func (c *Client) Stream(ctx context.Context, msgs []Message, onDelta, onServer, onReasoning func(string)) (*reply, error) {
	return c.stream(ctx, msgs, onDelta, onServer, onReasoning, true)
}

// StreamPlain — тот же запрос, но без инструментов: им заканчиваем ход,
// когда шаги на инструменты кончились и модели пора подвести итог.
func (c *Client) StreamPlain(ctx context.Context, msgs []Message, onDelta func(string)) (*reply, error) {
	return c.stream(ctx, msgs, onDelta, nil, nil, false)
}

func (c *Client) stream(ctx context.Context, msgs []Message, onDelta, onServer, onReasoning func(string), withTools bool) (*reply, error) { // Окружение — как в DSH: одна системная строка перед всей историей,
	// каждый запрос заново, чтобы каталог был текущим.
	if len(msgs) == 0 || msgs[0].Role != "system" {
		msgs = append([]Message{{Role: "system", Content: systemEnvironment(supportsWeb(c.model))}}, msgs...)
	}
	// История могла набрать шаги серверных веб-инструментов там, где их
	// объявляли: модели без них эти поля ни к чему.
	if !supportsWeb(c.model) {
		msgs = withoutServerCalls(msgs)
	}
	// Документированное latest_reminder знает только Flash. Модели без него
	// получают ту же дату обычной репликой пользователя, как раньше.
	if !supportsReminder(c.model) {
		msgs = remindersAsUser(msgs)
	}
	body := map[string]any{
		"model":            c.model,
		"messages":         msgs,
		"stream":           true,
		"stream_options":   map[string]bool{"include_usage": true},
		"reasoning_effort": c.effort,
	}
	if withTools {
		tools := toolDefs()
		if supportsWeb(c.model) {
			tools = append(serverTools(), tools...)
		}
		body["tools"] = tools
	}
	if supportsTitle(c.model) {
		body["title"] = map[string]bool{"enabled": true}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, raw)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, c.authError(resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	res := newStreamResult()
	watch := watchIdle(resp.Body, c.onWait)
	defer watch.stop()
	if err := readSSE(watch, res, onDelta, onServer, onReasoning); err != nil {
		// Замолчавший поток — не ответ и не обрыв: так и говорим, иначе
		// человек видит пустую строку ожидания до общего предела хода.
		if watch.stalled() {
			return res.reply(), fmt.Errorf("%w: no data for %s", errStreamStalled, streamIdle)
		}
		return res.reply(), err
	}
	if err := res.finish(); err != nil {
		return res.reply(), err
	}
	return res.reply(), nil
}

// idleReader следит за потоком: пока куски идут, он молчит, а если данных нет
// дольше streamIdle, закрывает тело — тогда чтение возвращается с ошибкой
// сразу, а не через общий предел запроса.
type idleReader struct {
	body io.ReadCloser
	last atomic.Int64 // время последнего куска, unix nano
	done chan struct{}
	once sync.Once
	hung atomic.Bool
}

func watchIdle(body io.ReadCloser, onWait func(time.Duration)) *idleReader {
	r := &idleReader{body: body, done: make(chan struct{})}
	r.last.Store(time.Now().UnixNano())
	// Сроки берём один раз: запрос живёт с теми, что были при его отправке,
	// и сторож не читает общие переменные, пока его не остановили.
	limit, notice, repeat := streamIdle, waitNotice, waitRepeat
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		// Первое сообщение о молчании — через notice, дальше каждые repeat:
		// человек должен видеть, что программа ждёт, а не встала.
		next := notice
		for {
			select {
			case <-r.done:
				return
			case <-ticker.C:
				idle := time.Since(time.Unix(0, r.last.Load()))
				if idle > limit {
					r.hung.Store(true)
					_ = body.Close()
					return
				}
				if onWait != nil && idle >= next {
					onWait(idle)
					next = idle + repeat
				}
			}
		}
	}()
	return r
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// stop гасит сторожа: поток дочитан или закрыт вызывающим.
func (r *idleReader) stop() { r.once.Do(func() { close(r.done) }) }

// stalled — поток замолчал, и ответа из него уже не будет.
func (r *idleReader) stalled() bool { return r.hung.Load() }

// send отправляет запрос и повторяет его при сетевом сбое: пока ответ не
// начался, запрос ничего не изменил ни здесь, ни на сервере, поэтому повтор
// безопасен. Ошибки HTTP (400, 401, 500) не повторяются — это ответ, а не
// сбой связи, и на повтор они ответят так же.
func (c *Client) send(ctx context.Context, raw []byte) (*http.Response, error) {
	base := c.base
	if base == "" {
		base = apiBase
	}
	delay := c.delay
	if delay <= 0 {
		delay = retryDelay
	}
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		c.auth(req)

		resp, err := c.http.Do(req)
		if err == nil {
			return resp, nil
		}
		// Отменённый ход и последняя попытка повтора не заслуживают.
		if attempt == requestAttempts || ctx.Err() != nil {
			return nil, err
		}
		if c.onRetry != nil {
			c.onRetry(attempt+1, requestAttempts, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
		delay *= 2
	}
}

// withoutServerCalls убирает шаги веб-инструментов из копии истории: модели,
// которой этих инструментов не объявляли, их поля не нужны. Исходный срез
// остаётся нетронутым — иначе шаги пропали бы из сохранённой истории.
func withoutServerCalls(msgs []Message) []Message {
	needed := false
	for _, m := range msgs {
		if len(m.ServerToolCalls) > 0 {
			needed = true
			break
		}
	}
	if !needed {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		out[i].ServerToolCalls = nil
	}
	return out
}

// remindersAsUser переписывает дату в обычную реплику пользователя для модели
// без latest_reminder: роль меняется, текст остаётся тем же в обёртке
// <system-reminder>. Копия, чтобы сохранённая история не поехала.
func remindersAsUser(msgs []Message) []Message {
	needed := false
	for _, m := range msgs {
		if m.Role == "latest_reminder" {
			needed = true
			break
		}
	}
	if !needed {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if out[i].Role != "latest_reminder" {
			continue
		}
		out[i].Role = "user"
		if text, ok := out[i].Content.(string); ok {
			out[i].Content = "<system-reminder>\n" + text + "\n</system-reminder>"
		}
	}
	return out
}

// streamResult собирает ответ: текст, размышления, вызовы по index,
// серверные вызовы, источники, причину остановки и расход токенов.
type streamResult struct {
	text        strings.Builder
	title       string
	reasoning   strings.Builder
	calls       map[int]*ToolCall
	order       []int
	server      map[string]*serverCall
	serverOrder []string
	serverSteps []json.RawMessage
	serverRaw   json.RawMessage
	refusal     string
	stopReason  string
	done        bool
	usage       tokenUsage
}

// reply отдаёт собранное наружу: и при ошибке тоже, чтобы вызывающий видел,
// что успело прийти.
func (s *streamResult) reply() *reply {
	return &reply{
		Text:            s.text.String(),
		Title:           s.title,
		Reasoning:       s.reasoning.String(),
		Calls:           s.ordered(),
		ServerToolCalls: s.serverRaw,
		Usage:           s.usage,
	}
}

// mergeServerCalls накапливает шаги серверных вызовов. API присылает готовый
// список в последнем куске, но если блоки пришли по отдельности, ранние шаги
// терять нельзя: в signature лежит текст прочитанной страницы. Повтор шага
// (тот же JSON) не дублируется, а null и мусор не превращаются в блок.
func (s *streamResult) mergeServerCalls(raw json.RawMessage) {
	var steps []json.RawMessage
	if json.Unmarshal(raw, &steps) != nil {
		return
	}
	for _, step := range steps {
		known := false
		for _, have := range s.serverSteps {
			if bytes.Equal(have, step) {
				known = true
				break
			}
		}
		if !known {
			s.serverSteps = append(s.serverSteps, append(json.RawMessage(nil), step...))
		}
	}
	if len(s.serverSteps) == 0 {
		return
	}
	if out, err := json.Marshal(s.serverSteps); err == nil {
		s.serverRaw = out
	}
}

// newStreamResult — пустой результат с готовыми картами вызовов.
func newStreamResult() *streamResult {
	return &streamResult{
		calls:  make(map[int]*ToolCall),
		server: make(map[string]*serverCall),
	}
}

// addServer запоминает серверный вызов, возвращая true только для нового:
// заметку о поиске видно один раз, даже если блок пришёл повторно.
func (s *streamResult) addServer(call serverCall) bool {
	if s.server == nil {
		s.server = make(map[string]*serverCall)
	}
	key := call.ID
	if key == "" {
		// Без id различаем вызов по его сути: те же запросы или та же
		// страница — тот же вызов, а не новый.
		key = call.Action.Type + "|" + strings.Join(call.Action.Queries, "|") + "|" + call.Action.URL
		if call.Page != nil {
			key += "|" + call.Page.URL
		}
	}
	if _, seen := s.server[key]; seen {
		return false
	}
	s.server[key] = &call
	s.serverOrder = append(s.serverOrder, key)
	return true
}

// add дописывает кусок вызова инструмента. Индекс приходит в каждом куске,
// id и имя — только в первом, аргументы копятся строкой.
func (s *streamResult) add(index int, id, kind, name, args string) {
	if s.calls == nil {
		s.calls = make(map[int]*ToolCall)
	}
	call, ok := s.calls[index]
	if !ok {
		call = &ToolCall{Type: "function"}
		s.calls[index] = call
		s.order = append(s.order, index)
	}
	if id != "" {
		call.ID = id
	}
	if kind != "" {
		call.Type = kind
	}
	if name != "" {
		call.Function.Name = name
	}
	call.Function.Arguments += args
}

// ordered возвращает вызовы в порядке индексов.
func (s *streamResult) ordered() []ToolCall {
	out := make([]ToolCall, 0, len(s.order))
	for _, index := range s.order {
		out = append(out, *s.calls[index])
	}
	return out
}

// errRefused — ответ отклонён проверкой контента: картинки или текст не прошли
// проверку. Ход из-за этого не откатывается: сделанное остаётся в истории.
var errRefused = errors.New("response refused by the content check")

// errCutOff — ответ оборвался: кончился лимит длины или поток закрылся, не
// дойдя до [DONE]. Текст, который успел прийти, ещё можно сохранить и показать.
var errCutOff = errors.New("answer was cut off")

// streamIdle — сколько поток может молчать, прежде чем считать его мёртвым.
// Сервер присылает куски по мере ответа, поэтому молчание дольше трёх минут —
// не думающая модель: без этого срока ход висел до общего предела в десять
// минут, и человек видел не ответ, а пустую строку ожидания.
var streamIdle = 180 * time.Second

// errStreamStalled — поток открыт, но данных в нём нет: ответ не придёт.
var errStreamStalled = errors.New("the stream went silent")

// Первое «сервер молчит» — через waitNotice, дальше каждые waitRepeat:
// ровно столько тишины человек терпит, не понимая, идёт ли работа.
var (
	waitNotice = 20 * time.Second
	waitRepeat = 30 * time.Second
)

// finish проверяет, что поток дошёл до конца и вызовы пригодны для отправки.
func (s *streamResult) finish() error {
	if !s.done {
		return fmt.Errorf("%w: the stream ended before [DONE]", errCutOff)
	}
	if s.refusal != "" {
		return fmt.Errorf("%w: %s", errRefused, s.refusal)
	}
	switch s.stopReason {
	case "length":
		return fmt.Errorf("%w: the length limit was reached", errCutOff)
	case "content_filter":
		return fmt.Errorf("%w: the answer was blocked by the content filter", errRefused)
	}
	for _, call := range s.calls {
		if call.ID == "" || call.Function.Name == "" {
			return fmt.Errorf("incomplete tool call in the stream")
		}
	}
	return nil
}

// maxStreamChunk — предел накопленного события: одну огромную строку
// bufio всё равно дочитает целиком, но склеенное событие сверх предела
// отвергается понятной ошибкой, а не съедает память.
const maxStreamChunk = 8 << 20

// readSSE разбирает поток "data: {...}" до "[DONE]" и зовёт onDelta на каждый кусок текста,
// а onServer — на каждый новый серверный вызов.
// Событие может быть разбито на несколько строк "data:" (спецификация SSE
// склеивает их через перевод строки): накопленное пробуется как JSON после
// каждой строки, а неразобранное на пустой строке — ошибка.
func readSSE(r io.Reader, res *streamResult, onDelta, onServer, onReasoning func(string)) error {
	br := bufio.NewReader(r)
	var pending strings.Builder

	apply := func(ch *streamChunk) error {
		if ch.Error != nil {
			return fmt.Errorf("API: %s", ch.Error.Message)
		}
		if ch.Usage != nil {
			res.usage = *ch.Usage
		}
		if len(ch.Choices) == 0 {
			return nil
		}
		choice := ch.Choices[0]
		if choice.FinishReason != "" {
			res.stopReason = choice.FinishReason
		}
		if choice.Delta.Title != "" {
			res.title = choice.Delta.Title
		}
		if choice.Delta.ReasoningContent != "" {
			res.reasoning.WriteString(choice.Delta.ReasoningContent)
			if onReasoning != nil {
				onReasoning(choice.Delta.ReasoningContent)
			}
		}
		if choice.Delta.Content != "" {
			res.text.WriteString(choice.Delta.Content)
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}
		if choice.Delta.Refusal != "" {
			res.refusal += choice.Delta.Refusal
		}
		for _, part := range choice.Delta.ToolCalls {
			res.add(part.Index, part.ID, part.Type, part.Function.Name, part.Function.Arguments)
		}
		if len(choice.Delta.ServerToolCalls) > 0 {
			// Блок приходит целиком; шаги копятся, чтобы signature прочитанных
			// страниц не терялся, а заметки собираются из того же блока.
			res.mergeServerCalls(choice.Delta.ServerToolCalls)
			var steps []serverStep
			if json.Unmarshal(choice.Delta.ServerToolCalls, &steps) == nil {
				for _, step := range steps {
					for _, call := range step.Calls {
						if res.addServer(call) && onServer != nil {
							onServer(serverNote(call))
						}
					}
				}
			}
		}
		return nil
	}
	parse := func(payload string) (*streamChunk, bool) {
		var ch streamChunk
		if json.Unmarshal([]byte(payload), &ch) != nil {
			return nil, false
		}
		return &ch, true
	}
	badChunk := func(payload string) error {
		return fmt.Errorf("bad stream chunk: %s", clip(oneLine(payload), 120))
	}

	for {
		line, readErr := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "data:"):
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "[DONE]" {
				res.done = true
				return nil
			}
			if payload == "" {
				break
			}
			if pending.Len() > 0 {
				pending.WriteByte('\n')
				pending.WriteString(payload)
			} else if ch, ok := parse(payload); ok {
				if err := apply(ch); err != nil {
					return err
				}
				break
			} else {
				pending.WriteString(payload)
			}
			if pending.Len() > maxStreamChunk {
				return fmt.Errorf("stream chunk is larger than %d MB", maxStreamChunk>>20)
			}
			if ch, ok := parse(pending.String()); ok {
				pending.Reset()
				if err := apply(ch); err != nil {
					return err
				}
			}
		case line == "":
			if pending.Len() > 0 {
				return badChunk(pending.String())
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return fmt.Errorf("read stream: %w", readErr)
			}
			if pending.Len() > 0 {
				return badChunk(pending.String())
			}
			return nil
		}
	}
}

// serverStep — один шаг серверного инструмента: размышление и сделанные вызовы.
// Так приходят и поиск, и чтение страниц: их исполняет DeepSeek, а не клиент.
type serverStep struct {
	Index int          `json:"index"`
	Calls []serverCall `json:"calls"`
}

// serverCall — поиск (сразу по нескольким запросам), чтение страницы или
// открытие страницы внутри поиска.
type serverCall struct {
	Index  int    `json:"index"`
	ID     string `json:"id"`
	Type   string `json:"type"` // deepseek_web_search, deepseek_read_url
	Action struct {
		Type    string   `json:"type"`
		Queries []string `json:"queries"`
		URL     string   `json:"url"`
	} `json:"action"`
	Page *struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	} `json:"page"`
}

// oneLine сжимает многострочную выжимку в одну строку.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// clip обрезает строку многоточием, не добавляя переводов строки.
func clip(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

// --- картинки ---------------------------------------------------------------
// deepseek-flash читает картинки нативно: content пользовательского сообщения
// становится массивом частей, текст и image_url на каждую картинку. Файлы с
// диска уходят base64 data URL, ссылки — как есть.

// maxImageBytes — предел файла картинки: base64 и запрос утраивают его в
// памяти, а сам файл навсегда остаётся в history.json.
const maxImageBytes = 20 << 20

// maxImageURL — предел длины ссылки на картинку по документации API.
const maxImageURL = 8192

// contentPart — один блок пользовательского сообщения.
type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

// imageURL — ссылка на картинку: http(s) адрес или data URL.
type imageURL struct {
	URL string `json:"url"`
}

// userContent собирает content для user-сообщения: обычный текст, или текст
// с картинками, если они переданы.
func userContent(text string, images []string) (any, error) {
	if len(images) == 0 {
		return text, nil
	}
	parts := make([]contentPart, 0, len(images)+1)
	if strings.TrimSpace(text) != "" {
		parts = append(parts, contentPart{Type: "text", Text: text})
	}
	for _, ref := range images {
		url, err := imageSource(ref)
		if err != nil {
			return nil, err
		}
		parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
	}
	return parts, nil
}

// imageSource превращает путь или ссылку в то, что принимает API. Ведущий
// "~/" раскрывается как домашний каталог: в примерах README так короче.
func imageSource(ref string) (string, error) {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		// Ссылку скачивает DeepSeek, поэтому ограничения её, а не файла.
		if length := utf8.RuneCountInString(ref); length > maxImageURL {
			return "", fmt.Errorf("image link is %d characters, more than the %d limit: use a file or a data URL", length, maxImageURL)
		}
		return ref, nil
	}
	if strings.HasPrefix(ref, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("image %s: %w", ref, err)
		}
		ref = filepath.Join(home, ref[2:])
	}
	info, err := os.Stat(ref)
	if err != nil {
		return "", fmt.Errorf("image %s: %w", ref, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("image %s: not a regular file", ref)
	}
	if info.Size() > maxImageBytes {
		return "", fmt.Errorf("image %s: %.1f MB is more than the %d MB limit", ref, float64(info.Size())/(1<<20), maxImageBytes>>20)
	}
	raw, err := os.ReadFile(ref)
	if err != nil {
		return "", fmt.Errorf("image %s: %w", ref, err)
	}
	kind := imageType(raw)
	if kind == "" {
		return "", fmt.Errorf("image %s: only JPEG, PNG, GIF and WebP are supported", ref)
	}
	return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(raw), nil
}

// imageType определяет формат по первым байтам: расширение ничего не
// доказывает, а переименованный текстовый файл уехал бы в историю как PNG.
func imageType(raw []byte) string {
	switch {
	case len(raw) > 3 && raw[0] == 0xff && raw[1] == 0xd8:
		return "image/jpeg"
	case len(raw) > 8 && string(raw[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(raw) > 6 && (string(raw[:6]) == "GIF87a" || string(raw[:6]) == "GIF89a"):
		return "image/gif"
	case len(raw) > 12 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}
