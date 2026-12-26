package main

// main_test.go — the parts worth pinning down without the network: tool
// call assembly, stream completeness, history trimming and image content.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Напоминание с датой — стоковый формат приложения: date,weekday,,Web,language.
func TestReminderText(t *testing.T) {
	t.Setenv("LC_ALL", "ru_RU.UTF-8")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANG", "")
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	if got, want := reminderText(now), "2026-12-25,Пятница,,Web,русский"; got != want {
		t.Fatalf("reminder = %q, want %q", got, want)
	}

	t.Setenv("LC_ALL", "zz_ZZ")
	if got, want := reminderText(now), "2026-12-25,Friday,,Web,English"; got != want {
		t.Fatalf("unknown locale reminder = %q, want %q", got, want)
	}
}

// Сообщение с датой уходит документированной ролью latest_reminder и без
// обёрток: API принимает его только строкой "date,weekday,,platform,language".
func TestReminderMessage(t *testing.T) {
	t.Setenv("LC_ALL", "ru_RU.UTF-8")
	msg := reminderMessage()
	if msg.Role != "latest_reminder" {
		t.Fatalf("role = %q, want latest_reminder", msg.Role)
	}
	text, ok := msg.Content.(string)
	if !ok {
		t.Fatalf("content = %T, want a string", msg.Content)
	}
	if strings.ContainsAny(text, "<>") {
		t.Fatalf("content = %q, want a bare reminder", text)
	}
	if got := strings.Count(text, ","); got != 4 {
		t.Fatalf("content = %q, want four commas", text)
	}
}

// Окружение — одна системная строка DSH с текущим каталогом в кавычках.
func TestSystemEnvironment(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	want := "Current working directory: " + strconv.Quote(wd) + "."
	if got := systemEnvironment(false); got != want {
		t.Fatalf("environment = %q, want %q", got, want)
	}
	withWeb := systemEnvironment(true)
	if !strings.HasPrefix(withWeb, want) || !strings.Contains(withWeb, "deepseek_web_search") {
		t.Fatalf("environment with server tools = %q", withWeb)
	}
}

// Этап — последняя законченная фраза размышлений; короткие обрывки не в счёт.
func TestStage(t *testing.T) {
	s := &stage{}
	if got := s.push("Thinking about the question"); got != "" {
		t.Fatalf("unfinished thought became a stage: %q", got)
	}
	got := s.push(". Then we search the web for the latest model.")
	if !strings.Contains(got, "search the web") {
		t.Fatalf("stage = %q", got)
	}
	if got := s.push(" OK. "); got == "OK" || got == "" {
		t.Fatalf("a short fragment replaced the stage: %q", got)
	}
}

// Streaming sends a tool call in pieces: id and name first, arguments after.
func TestStreamResultAdd(t *testing.T) {
	res := newStreamResult()
	res.add(0, "call_1", "function", "shell", `{"comm`)
	res.add(0, "", "", "", `and":"ls"}`)
	res.add(1, "call_2", "function", "shell", `{"command":"pwd"}`)
	res.done = true

	calls := res.ordered()
	if len(calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(calls))
	}
	if calls[0].ID != "call_1" || calls[0].Function.Name != "shell" {
		t.Fatalf("first call lost its identity: %+v", calls[0])
	}
	if want := `{"command":"ls"}`; calls[0].Function.Arguments != want {
		t.Fatalf("arguments = %q, want %q", calls[0].Function.Arguments, want)
	}
	if calls[1].Function.Name != "shell" {
		t.Fatalf("second call = %+v", calls[1])
	}
}

// A stream without [DONE], cut by length, or with a nameless call is not an answer.
func TestStreamFinish(t *testing.T) {
	cases := []struct {
		name string
		res  streamResult
		ok   bool
	}{
		{"complete", streamResult{done: true, calls: map[int]*ToolCall{}}, true},
		{"no done", streamResult{calls: map[int]*ToolCall{}}, false},
		{"length", streamResult{done: true, stopReason: "length", calls: map[int]*ToolCall{}}, false},
		{"filter", streamResult{done: true, stopReason: "content_filter", calls: map[int]*ToolCall{}}, false},
		{"refusal", streamResult{done: true, refusal: "blocked image", calls: map[int]*ToolCall{}}, false},
		{"nameless call", streamResult{done: true, calls: map[int]*ToolCall{0: {ID: "call_1"}}}, false},
	}
	for _, tc := range cases {
		err := tc.res.finish()
		if tc.ok && err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
	}
	// Отказ проверки контента — отдельная причина: по ней ход не откатывается.
	for name, err := range map[string]error{
		"refusal": (&streamResult{done: true, refusal: "blocked", calls: map[int]*ToolCall{}}).finish(),
		"filter":  (&streamResult{done: true, stopReason: "content_filter", calls: map[int]*ToolCall{}}).finish(),
	} {
		if !errors.Is(err, errRefused) {
			t.Fatalf("%s error is not a refusal: %v", name, err)
		}
	}
	// Оборванный ответ распознаётся отдельно: его текст ещё годится.
	for name, err := range map[string]error{
		"length":  (&streamResult{done: true, stopReason: "length", calls: map[int]*ToolCall{}}).finish(),
		"no done": (&streamResult{calls: map[int]*ToolCall{}}).finish(),
	} {
		if !errors.Is(err, errCutOff) {
			t.Fatalf("%s error is not a cut-off: %v", name, err)
		}
	}
}

// Trimming may only start at a user message, so tool results stay with their calls.
func TestTrimHistory(t *testing.T) {
	short := []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}}
	if got := trimHistory(short); len(got) != 2 {
		t.Fatalf("short history changed: %d messages", len(got))
	}

	big := strings.Repeat("x", historyBudget/2)
	var long []Message
	for i := 0; i < 5; i++ {
		long = append(long,
			Message{Role: "latest_reminder", Content: "2026-12-25,Friday,,Web,English"},
			Message{Role: "user", Content: big},
			Message{Role: "assistant", Content: "call", ToolCalls: []ToolCall{{ID: "c", Type: "function", Function: FunctionCall{Name: "shell"}}}},
			Message{Role: "tool", ToolCallID: "c", Content: "out"},
		)
	}
	got := trimHistory(long)
	if len(got) >= len(long) {
		t.Fatalf("long history was not trimmed: %d of %d", len(got), len(long))
	}
	if got[0].Role != "user" {
		t.Fatalf("trim started at %q, want a user message", got[0].Role)
	}
}

// stubClient отвечает заранее заданными ответами и помнит отправленную историю.
type stubClient struct {
	replies []*reply
	errs    []error
	seen    [][]Message
}

func (s *stubClient) take(i int) (*reply, error) {
	if i < len(s.replies) {
		var err error
		if i < len(s.errs) {
			err = s.errs[i]
		}
		return s.replies[i], err
	}
	return &reply{Text: "summary"}, nil
}

func (s *stubClient) Stream(_ context.Context, msgs []Message, _, _, _ func(string)) (*reply, error) {
	s.seen = append(s.seen, append([]Message(nil), msgs...))
	return s.take(len(s.seen) - 1)
}

func (s *stubClient) StreamPlain(_ context.Context, msgs []Message, _ func(string)) (*reply, error) {
	s.seen = append(s.seen, append([]Message(nil), msgs...))
	return s.take(len(s.seen) - 1)
}

// Ход ставит дату вплотную перед вопросом: другой порядок API отвергает.
func TestRunTurnReminderFirst(t *testing.T) {
	c := &stubClient{replies: []*reply{{Text: "ok"}}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "hello", "hello", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(ch.Msgs) != 3 {
		t.Fatalf("history = %d messages, want 3", len(ch.Msgs))
	}
	if ch.Msgs[0].Role != "latest_reminder" || ch.Msgs[1].Role != "user" {
		t.Fatalf("order = %q then %q, want latest_reminder then user", ch.Msgs[0].Role, ch.Msgs[1].Role)
	}
	if ch.Msgs[2].Role != "assistant" || ch.Msgs[2].Content != "ok" {
		t.Fatalf("answer = %+v", ch.Msgs[2])
	}
	if len(c.seen) != 1 || len(c.seen[0]) != 2 {
		t.Fatalf("request carried %d messages, want 2", len(c.seen[0]))
	}
}

// server_tool_calls уходят в историю байт в байт, переживают сохранение и
// возвращаются в следующем запросе: в signature лежит текст прочитанной страницы.
func TestRunTurnServerToolCalls(t *testing.T) {
	raw := json.RawMessage(`[{"index":0,"calls":[{"id":"srv_1","type":"deepseek_read_url",` +
		`"action":{"type":"read_link","url":"https://example.com"},"signature":"abc"}]}]`)
	c := &stubClient{replies: []*reply{{Text: "read", ServerToolCalls: raw}}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "summarize", "summarize", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	answer := ch.Msgs[len(ch.Msgs)-1]
	if string(answer.ServerToolCalls) != string(raw) {
		t.Fatalf("server_tool_calls = %s", answer.ServerToolCalls)
	}

	saved, err := json.Marshal(ch)
	if err != nil {
		t.Fatal(err)
	}
	var loaded chat
	if err := json.Unmarshal(saved, &loaded); err != nil {
		t.Fatal(err)
	}
	if string(loaded.Msgs[len(loaded.Msgs)-1].ServerToolCalls) != string(raw) {
		t.Fatalf("after reload = %s", loaded.Msgs[len(loaded.Msgs)-1].ServerToolCalls)
	}

	next := &stubClient{replies: []*reply{{Text: "again"}}}
	if err := runTurn(context.Background(), next, ch, "and again", "and again", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	resent := false
	for _, m := range next.seen[0] {
		if m.Role == "assistant" && string(m.ServerToolCalls) == string(raw) {
			resent = true
		}
	}
	if !resent {
		t.Fatal("server_tool_calls were not sent back in the next request")
	}
}

// Отказ проверки контента не откатывает ход: вопрос остаётся в истории,
// а следующий вопрос снова ставит дату вплотную перед собой.
func TestRunTurnRefusalKeepsHistory(t *testing.T) {
	c := &stubClient{replies: []*reply{{}}, errs: []error{errRefused}}
	ch := &chat{}
	err := runTurn(context.Background(), c, ch, "hello", "hello", nil, nil, nil)
	if !errors.Is(err, errRefused) {
		t.Fatalf("err = %v, want errRefused", err)
	}
	if len(ch.Msgs) != 2 || ch.Msgs[1].Role != "user" {
		t.Fatalf("history = %d messages, want the question kept", len(ch.Msgs))
	}

	next := &stubClient{replies: []*reply{{Text: "ok"}}}
	if err := runTurn(context.Background(), next, ch, "again", "again", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	sent := next.seen[0]
	for i, m := range sent {
		if m.Role == "latest_reminder" && (i+1 >= len(sent) || sent[i+1].Role != "user") {
			t.Fatalf("reminder at %d is not followed by a user message: %+v", i, sent)
		}
	}
}

// Отказ после ответов инструментов закрывает ход словами, а не tool-сообщением.
func TestRunTurnRefusalClosesOnTool(t *testing.T) {
	call := ToolCall{ID: "c1", Type: "function", Function: FunctionCall{Name: "shell", Arguments: `{"command":"true"}`}}
	c := &stubClient{
		replies: []*reply{{Calls: []ToolCall{call}}, {}},
		errs:    []error{nil, errRefused},
	}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); !errors.Is(err, errRefused) {
		t.Fatalf("err = %v, want errRefused", err)
	}
	last := ch.Msgs[len(ch.Msgs)-1]
	if last.Role != "assistant" || last.Content != refusalText {
		t.Fatalf("last message = %+v", last)
	}
}

// Отказ в итоговом запросе закрывает ход отказом, а не сообщением о лимите.
func TestRunTurnSummaryRefusal(t *testing.T) {
	var c stubClient
	for i := 0; i < maxSteps; i++ {
		c.replies = append(c.replies, &reply{Calls: []ToolCall{{
			ID:       "c" + strconv.Itoa(i),
			Type:     "function",
			Function: FunctionCall{Name: "nope", Arguments: "{}"},
		}}})
		c.errs = append(c.errs, nil)
	}
	c.replies = append(c.replies, &reply{})
	c.errs = append(c.errs, errRefused)

	ch := &chat{}
	if err := runTurn(context.Background(), &c, ch, "go", "go", nil, nil, nil); !errors.Is(err, errRefused) {
		t.Fatalf("err = %v, want errRefused", err)
	}
	last := ch.Msgs[len(ch.Msgs)-1]
	if last.Role != "assistant" || last.Content != refusalText {
		t.Fatalf("last message = %+v", last)
	}
}

// Модели без веб-инструментов шаги не уходят, а сохранённая история не меняется.
func TestWithoutServerCalls(t *testing.T) {
	raw := json.RawMessage(`[{"index":0}]`)
	msgs := []Message{
		{Role: "assistant", Content: "a", ServerToolCalls: raw},
		{Role: "user", Content: "b"},
	}
	got := withoutServerCalls(msgs)
	if len(got[0].ServerToolCalls) != 0 {
		t.Fatalf("steps were not stripped: %s", got[0].ServerToolCalls)
	}
	if len(msgs[0].ServerToolCalls) == 0 {
		t.Fatal("the stored history was mutated")
	}
	clean := []Message{{Role: "user", Content: "b"}}
	if &withoutServerCalls(clean)[0] != &clean[0] {
		t.Fatal("history without steps was copied")
	}
}

// Пустой ответ модели в историю не пишется: ход просит ответ ещё раз.
func TestRunTurnEmptyAnswerRetries(t *testing.T) {
	c := &stubClient{replies: []*reply{{}, {Text: "ok"}}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "hi", "hi", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.seen) != 2 {
		t.Fatalf("requests = %d, want a retry", len(c.seen))
	}
	if len(ch.Msgs) != 3 || ch.Msgs[2].Content != "ok" {
		t.Fatalf("history = %+v", ch.Msgs)
	}
}

// Если модель промолчала дважды, ход закрывается словами, а не пустой репликой.
func TestRunTurnEmptyAnswerNote(t *testing.T) {
	c := &stubClient{replies: []*reply{{}, {}}}
	ch := &chat{}
	var out strings.Builder
	if err := runTurn(context.Background(), c, ch, "hi", "hi", func(d string) { out.WriteString(d) }, nil, nil); err != nil {
		t.Fatal(err)
	}
	last := ch.Msgs[len(ch.Msgs)-1]
	if last.Content != emptyAnswerText || out.String() != emptyAnswerText {
		t.Fatalf("last = %q, shown = %q", last.Content, out.String())
	}
}

// Оборванный ответ не выбрасывается: пришедший текст остаётся в истории,
// а ход просит модель дописать.
func TestRunTurnCutOffKeepsText(t *testing.T) {
	c := &stubClient{
		replies: []*reply{{Text: "half an ans"}, {Text: "the rest is here."}},
		errs:    []error{errCutOff},
	}
	ch := &chat{}
	var out strings.Builder
	if err := runTurn(context.Background(), c, ch, "hi", "hi", func(d string) { out.WriteString(d) }, nil, nil); err != nil {
		t.Fatalf("a cut-off answer failed the turn: %v", err)
	}
	kept := false
	for _, m := range ch.Msgs {
		if text, ok := m.Content.(string); ok && strings.HasPrefix(text, "half") {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("the text that arrived was lost: %+v", ch.Msgs)
	}
	last := ch.Msgs[len(ch.Msgs)-1]
	if text, _ := last.Content.(string); last.Role != "assistant" || text != "the rest is here." {
		t.Fatalf("last = %+v", last)
	}
	if !strings.Contains(out.String(), "broke off") {
		t.Fatalf("no note shown: %q", out.String())
	}
}

// Оборванный ответ с неполными вызовами в историю не пишется.
func TestRunTurnCutOffRollsBackWithCalls(t *testing.T) {
	call := ToolCall{ID: "c1", Type: "function", Function: FunctionCall{Name: "nope", Arguments: "{}"}}
	c := &stubClient{replies: []*reply{{Text: "half", Calls: []ToolCall{call}}}, errs: []error{errCutOff}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "hi", "hi", nil, nil, nil); !errors.Is(err, errCutOff) {
		t.Fatalf("err = %v, want errCutOff", err)
	}
	if len(ch.Msgs) != 0 {
		t.Fatalf("history was kept: %+v", ch.Msgs)
	}
}

// Вызовы одного ответа идут одновременно, а результаты возвращаются в порядке
// вызовов: пять команд по полсекунды не должны складываться в две с половиной.
func TestRunTurnParallelCalls(t *testing.T) {
	pause := "sleep 0.5; echo %d"
	if runtime.GOOS == "windows" {
		pause = "Start-Sleep -Milliseconds 500; echo %d"
	}
	var calls []ToolCall
	for i := 0; i < 5; i++ {
		args, err := json.Marshal(map[string]any{
			"command":         fmt.Sprintf(pause, i),
			"timeout_seconds": 20,
		})
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, ToolCall{
			ID:       fmt.Sprintf("c%d", i),
			Type:     "function",
			Function: FunctionCall{Name: "shell", Arguments: string(args)},
		})
	}
	c := &stubClient{replies: []*reply{{Calls: calls}, {Text: "done"}}}
	ch := &chat{}
	started := time.Now()
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("five half-second calls took %v: they ran one after another", elapsed)
	}

	var results []Message
	for _, m := range ch.Msgs {
		if m.Role == "tool" {
			results = append(results, m)
		}
	}
	if len(results) != len(calls) {
		t.Fatalf("%d tool messages, want %d", len(results), len(calls))
	}
	for i, m := range results {
		if m.ToolCallID != calls[i].ID {
			t.Fatalf("result %d answers %q, want %q", i, m.ToolCallID, calls[i].ID)
		}
		if got := strings.TrimSpace(fmt.Sprint(m.Content)); got != strconv.Itoa(i) {
			t.Fatalf("result %d = %q, want the output of its own call", i, got)
		}
	}
}

// Оборванный на полуслове ответ модель дописывает: просьба уходит один раз.
func TestRunTurnNudgesUnfinishedAnswer(t *testing.T) {
	c := &stubClient{replies: []*reply{
		{Text: "Проверяю, на что похож этот отпечаток, по вебу"},
		{Text: "Похож на обычный браузер."},
	}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.seen) != 2 {
		t.Fatalf("requests = %d, want 2: the answer was not continued", len(c.seen))
	}
	var roles []string
	for _, m := range ch.Msgs {
		roles = append(roles, m.Role)
	}
	want := "latest_reminder,user,assistant,user,assistant"
	if got := strings.Join(roles, ","); got != want {
		t.Fatalf("roles = %s, want %s", got, want)
	}
	if ch.Msgs[3].Content != continueText {
		t.Fatalf("nudge = %v", ch.Msgs[3].Content)
	}
	if len(c.seen[1]) != 4 {
		t.Fatalf("second request carried %d messages, want 4", len(c.seen[1]))
	}
}

// Законченный ответ не дописывается: лишний шаг на это не тратится.
func TestRunTurnNoNudgeOnFinishedAnswer(t *testing.T) {
	c := &stubClient{replies: []*reply{{Text: "Отпечаток чистый."}}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(c.seen))
	}
}

// Дописываем один раз: второй оборванный ответ остаётся как есть.
func TestRunTurnNudgesOnce(t *testing.T) {
	c := &stubClient{replies: []*reply{
		{Text: "начинаю проверять, на что похож этот отпечаток по вебу"},
		{Text: "и снова не докончил, хотя обещал дойти до конца"},
		{Text: "готово."},
	}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(c.seen))
	}
}

// Фраза-обещание в конце: модель сказала «смотрю» и закончила ход, хотя
// точку поставила.
func TestAnnouncedAction(t *testing.T) {
	promises := []string{
		"Отлично — хеш нашёлся в базе TLS-отпечатков. Смотрю, что она про него говорит.",
		"Смотрю, что она про него говорит.",
		"Итак, проверяю, что вернул поиск.",
		"Now I will read the page.",
		"Let me check the output.",
	}
	for _, text := range promises {
		if !announcedAction(text) {
			t.Fatalf("announcedAction(%q) = false, want a nudge", text)
		}
	}
	finished := []string{
		"Отпечаток чистый: JA3 совпал с Chrome.",
		"Готово.",
		"Нашёл: это uTLS с отпечатком Chrome.",
		"",
	}
	for _, text := range finished {
		if announcedAction(text) {
			t.Fatalf("announcedAction(%q) = true, want no nudge", text)
		}
	}
}

// Ход, кончившийся обещанием шага, дописывается: точка в конце — не признак
// законченного ответа.
func TestRunTurnNudgesAnnouncedAction(t *testing.T) {
	c := &stubClient{replies: []*reply{
		{Text: "Хеш нашёлся в базе. Смотрю, что она про него говорит."},
		{Text: "База говорит, что это uTLS с отпечатком Chrome."},
	}}
	ch := &chat{}
	if err := runTurn(context.Background(), c, ch, "go", "go", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.seen) != 2 {
		t.Fatalf("requests = %d, want 2: the promised step was not asked for", len(c.seen))
	}
	if got, _ := ch.Msgs[len(ch.Msgs)-1].Content.(string); !strings.HasPrefix(got, "База говорит") {
		t.Fatalf("last answer = %v", got)
	}
}

// Признак обрыва: ответ не кончается знаком конца предложения.
func TestUnfinished(t *testing.T) {
	cases := map[string]bool{
		"":                              false,
		"Готово.":                       false,
		"Правда?":                       false,
		"«всё»":                         false,
		"Вот код:\n```\nlet x = 1\n```": false,
		"Проверяю, на что похож, по вебу": true,
		"Вот список:": true,
		"проверяю…":   true,
		"уже закончил, но не поставил точку": true,
	}
	for text, want := range cases {
		if got := unfinished(text); got != want {
			t.Fatalf("unfinished(%q) = %v, want %v", text, got, want)
		}
	}
}

// Ошибка уходит в errors.log: иначе от сбоя не остаётся следов.
func TestLogError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logError(errors.New("boom\nsecond line"))
	raw, err := os.ReadFile(configPath("errors.log"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(string(raw))
	stamp, message, ok := strings.Cut(text, " ")
	if !ok || message != "boom second line" {
		t.Fatalf("log = %q", text)
	}
	if _, err := time.Parse(time.RFC3339, stamp); err != nil {
		t.Fatalf("timestamp %q: %v", stamp, err)
	}
}

// Text alone stays a string; with a picture it becomes content parts.
func TestUserContent(t *testing.T) {
	plain, err := userContent("hello", nil)
	if err != nil || plain != "hello" {
		t.Fatalf("plain content = %v, %v", plain, err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "dot.png")
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
	if err := os.WriteFile(path, png, 0o600); err != nil {
		t.Fatal(err)
	}
	content, err := userContent("what is this", []string{path})
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := content.([]contentPart)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v, want two parts", content)
	}
	if parts[0].Type != "text" || parts[1].ImageURL == nil {
		t.Fatalf("unexpected parts: %#v", parts)
	}
	if !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("image is not a png data url: %.40s", parts[1].ImageURL.URL)
	}

	bad := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(bad, []byte("plain text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := userContent("x", []string{bad}); err == nil {
		t.Fatal("a non-image file must be rejected")
	}
}

func TestChatTitle(t *testing.T) {
	if got := chatTitle("  hello\nworld"); got != "hello" {
		t.Fatalf("chatTitle = %q", got)
	}
	long := strings.Repeat("я", 50)
	if got := chatTitle(long); len([]rune(got)) != 41 {
		t.Fatalf("long title length = %d, want 41", len([]rune(got)))
	}
}

// Один инструмент клиента (shell) и два серверных: каждая декларация должна
// быть тем, что API принимает за function tool или за серверный инструмент.
func TestToolDefs(t *testing.T) {
	defs := toolDefs()
	wantLocal := []string{"shell"}
	if len(defs) != len(wantLocal) {
		t.Fatalf("got %d client tools, want %d", len(defs), len(wantLocal))
	}
	for i, def := range defs {
		if def["type"] != "function" {
			t.Fatalf("tool %d type = %v, want function", i, def["type"])
		}
		fn, ok := def["function"].(map[string]any)
		if !ok {
			t.Fatalf("tool %d has no function block: %v", i, def)
		}
		if fn["name"] != wantLocal[i] {
			t.Fatalf("tool %d name = %v, want %s", i, fn["name"], wantLocal[i])
		}
		params, ok := fn["parameters"].(map[string]any)
		if !ok || params["type"] != "object" {
			t.Fatalf("tool %s has no object parameters: %v", wantLocal[i], fn["parameters"])
		}
		if _, err := json.Marshal(def); err != nil {
			t.Fatalf("%s does not marshal: %v", wantLocal[i], err)
		}
	}

	server := serverTools()
	if len(server) != 2 {
		t.Fatalf("got %d server tools, want 2", len(server))
	}
	wantServer := []string{"deepseek_web_search", "deepseek_read_url"}
	for i, def := range server {
		if def["type"] != wantServer[i] {
			t.Fatalf("server tool %d: type = %v, want %s", i, def["type"], wantServer[i])
		}
	}
}

// A tool result must reach the API with role and tool_call_id, not as plain text.
func TestToolMessageJSON(t *testing.T) {
	msg := Message{Role: "tool", ToolCallID: "call_1", Content: "ok"}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back["role"] != "tool" || back["tool_call_id"] != "call_1" {
		t.Fatalf("unexpected JSON: %s", raw)
	}
	if _, has := back["tool_calls"]; has {
		t.Fatalf("empty tool_calls must be omitted: %s", raw)
	}
}

// The timeout must kill the whole process group: a child holding the pipe
// used to keep the call alive for the full sleep.
func TestRunShellTimeout(t *testing.T) {
	started := time.Now()
	out := runShell(context.Background(), "sleep 30 & sleep 30; echo done", 1)
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("shell returned after %v, want about a second", elapsed)
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("no timeout notice in output: %q", out)
	}
	if strings.Contains(out, "done") {
		t.Fatalf("command finished despite the timeout: %q", out)
	}
}

// Markdown turns into ANSI: bold, headings, bullets, inline code without a
// background (colour only).
func TestRenderLine(t *testing.T) {
	if renderLine("") != "" {
		t.Fatal("blank line must stay blank")
	}
	if got := renderLine("**bold**"); !strings.HasPrefix(got, ansiBold) || !strings.HasSuffix(got, ansiReset) {
		t.Fatalf("bold = %q", got)
	}
	if got := renderLine("## Title"); got != ansiBold+"TITLE"+ansiReset {
		t.Fatalf("heading = %q", got)
	}
	if got := renderLine("- item"); !strings.HasPrefix(got, "• item") {
		t.Fatalf("bullet = %q", got)
	}
	if got := renderLine("a `code` b"); !strings.Contains(got, ansiCode) || strings.Contains(got, "\x1b[7m") {
		t.Fatalf("code span = %q", got)
	}
}

// Tables lose the separator row and get aligned columns.
func TestTable(t *testing.T) {
	rows := parseTable([]string{"| Name | Size |", "|---|---:|", "| a | 12 |", "| longer | 3 |"})
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	widths := columnWidths(rows)
	first := stripAnsi(wrapRow(rows[0], widths)[0])
	if !strings.Contains(first, "Name") || !strings.Contains(first, "│") || !strings.Contains(first, "Size") {
		t.Fatalf("header = %q", first)
	}
	if got := stripAnsi(wrapRow(rows[2], widths)[0]); !strings.HasPrefix(got, "longer") {
		t.Fatalf("row = %q", got)
	}
}

// <br> inside a cell becomes a space, so the row stays one line.
func TestTableBreaks(t *testing.T) {
	rows := parseTable([]string{"| A | B |", "| x<br>y | z<br/>w |"})
	line := stripAnsi(wrapRow(rows[1], columnWidths(rows))[0])
	if strings.Contains(line, "<br") {
		t.Fatalf("tag left in row: %q", line)
	}
	if !strings.Contains(line, "x y") || !strings.Contains(line, "z w") {
		t.Fatalf("cells not normalized: %q", line)
	}
}

// Wide tables are squeezed into the window, cells are cut with an ellipsis.
func TestFitWidths(t *testing.T) {
	widths := fitWidths([]int{10, 10, 10}, 20)
	total := 3 * 2
	for _, width := range widths {
		total += width
	}
	if total > 20 {
		t.Fatalf("total %d > 20: %v", total, widths)
	}
	for _, line := range wrapText("alpha beta gamma", 6) {
		if len([]rune(line)) > 6 {
			t.Fatalf("wrapped line too long: %q", line)
		}
	}
	wrapped := wrapText("abcdefghij", 4)
	if len(wrapped) != 3 || wrapped[0] != "abcd" {
		t.Fatalf("long word wrap = %v", wrapped)
	}
}

// The horizontal rule spans the table width and marks column crossings.
func TestTableRule(t *testing.T) {
	rule := stripAnsi(tableRule([]int{4, 6}))
	if len([]rune(rule)) != 4+3+6 {
		t.Fatalf("rule width = %d, want 13: %q", len([]rune(rule)), rule)
	}
	if !strings.Contains(rule, "┼") {
		t.Fatalf("no crossing: %q", rule)
	}
}

// Terminal escape sequences from the model must never reach the terminal.
func TestSanitize(t *testing.T) {
	in := "a\x1b[31mred\x1b[0m b\x1b]0;title\x07 c\x07\x08"
	if got := sanitize(in); got != "ared b c" {
		t.Fatalf("sanitize = %q", got)
	}
}

// Wide characters count as two cells, so CJK tables stay aligned.
func TestDisplayWidth(t *testing.T) {
	if got := displayWidth("中文"); got != 4 {
		t.Fatalf("displayWidth(中文) = %d", got)
	}
	if got := displayWidth("abc"); got != 3 {
		t.Fatalf("displayWidth(abc) = %d", got)
	}
	rows := parseTable([]string{"| A | 中文 |", "| b | x |"})
	widths := columnWidths(rows)
	line := stripAnsi(wrapRow(rows[1], widths)[0])
	grid := strings.Index(line, "│")
	if grid != widths[0]+1 {
		t.Fatalf("grid at %d, want %d: %q", grid, widths[0]+1, line)
	}
}

// Настройки: неизвестные значения из файла заменяются значениями по умолчанию.
func TestStoreNormalize(t *testing.T) {
	cases := []struct {
		model, effort string
		wantModel     string
		wantEffort    string
	}{
		{"", "", defaultModel, defaultEffort},
		{"deepseek-v4-pro", "max", "deepseek-v4-pro", "max"},
		{"gone-model", "high", defaultModel, "high"},
		{"deepseek-flash", "extreme", "deepseek-flash", defaultEffort},
	}
	for _, c := range cases {
		s := &store{Model: c.model, Effort: c.effort}
		s.normalize()
		if s.Model != c.wantModel || s.Effort != c.wantEffort {
			t.Fatalf("%q/%q became %q/%q, want %q/%q",
				c.model, c.effort, s.Model, s.Effort, c.wantModel, c.wantEffort)
		}
	}
}

// /model принимает номер, id и уровень, а мусор не меняет настройки.
func TestModelCommand(t *testing.T) {
	s := &store{Model: "deepseek-flash", Effort: "high"}
	if modelCommand("2", s) != true || s.Model != "deepseek-v4-pro" {
		t.Fatalf("by number: model %q", s.Model)
	}
	if modelCommand("deepseek-flash", s) != true || s.Model != "deepseek-flash" {
		t.Fatalf("by id: model %q", s.Model)
	}
	if modelCommand("effort max", s) != true || s.Effort != "max" {
		t.Fatalf("effort: %q", s.Effort)
	}
	if modelCommand("effort silly", s) != false || s.Effort != "max" {
		t.Fatalf("bad effort changed the level: %q", s.Effort)
	}
	if modelCommand("nope", s) != false || s.Model != "deepseek-flash" {
		t.Fatalf("bad model changed the model: %q", s.Model)
	}
	if modelAcceptsImages("deepseek-v4-pro") {
		t.Fatal("pro should not take images")
	}
	if !modelAcceptsImages("deepseek-flash") {
		t.Fatal("flash should take images")
	}
}

// Строка ввода: вставка, движение курсора стрелками и правка по месту.
func TestEditorApply(t *testing.T) {
	e := &editor{}
	type step func()
	steps := []step{
		func() { e.apply('a') },
		func() { e.apply('b') },
		func() { e.apply('c') },
		func() { e.apply(keyLeft) },
		func() { e.apply('X') },
	}
	for _, s := range steps {
		s()
	}
	if got := string(e.buf); got != "abXc" || e.pos != 3 {
		t.Fatalf("after insert: %q pos %d", got, e.pos)
	}
	e.apply(keyHome)
	e.apply('1')
	if got := string(e.buf); got != "1abXc" {
		t.Fatalf("home insert: %q", got)
	}
	e.apply(keyEnd)
	e.apply(keyBackspace)
	if got := string(e.buf); got != "1abX" {
		t.Fatalf("backspace: %q", got)
	}
	e.apply(keyDelete)
	if got := string(e.buf); got != "1abX" {
		t.Fatalf("delete at end changed the line: %q", got)
	}
	e.apply(keyHome)
	e.apply(keyCtrlK)
	if got := string(e.buf); got != "" {
		t.Fatalf("ctrl-k: %q", got)
	}
}

// Пустые строки перед приглашением печатаются один раз, а не при каждой перерисовке.
func TestSplitPrompt(t *testing.T) {
	head, tail := splitPrompt("\n[1] › ")
	if head != "\n" || tail != "[1] › " {
		t.Fatalf("split: %q / %q", head, tail)
	}
	if head, tail := splitPrompt("› "); head != "" || tail != "› " {
		t.Fatalf("no newline: %q / %q", head, tail)
	}
}

// Option-сочетания в терминале: ESC DEL и ESC b/f/d, стрелки с модификатором.
func TestReadKeyOption(t *testing.T) {
	cases := map[string]rune{
		"\x1b\x7f":  keyAltBackspace,
		"\x1bb":     keyWordLeft,
		"\x1bf":     keyWordRight,
		"\x1bd":     keyAltDelete,
		"\x1b[1;3D": keyWordLeft,
		"\x1b[1;3C": keyWordRight,
		"\x1b[3;3~": keyAltDelete,
		"\x1b[D":    keyLeft,
		"\x1b[3~":   keyDelete,
		"\x1b[H":    keyHome,
		"\x1b[200~": keyPasteStart,
		"\x1b[201~": keyPasteEnd,
	}
	for in, want := range cases {
		got, err := readKey(bufio.NewReader(strings.NewReader(in)))
		if err != nil || got != want {
			t.Fatalf("%q decoded to %v (%v), want %v", in, got, err, want)
		}
	}
	// Одиночный Esc не ждёт следующую клавишу и не съедает её.
	if got, err := readKey(bufio.NewReader(strings.NewReader("\x1b"))); err != nil || got != keyUnknown {
		t.Fatalf("lone Esc = %v (%v)", got, err)
	}
}

// Вставка многострочного текста остаётся одной строкой ввода.
func TestPasteBecomesOneLine(t *testing.T) {
	e := &editor{}
	e.readPaste(bufio.NewReader(strings.NewReader("one\ntwo\r\nthree\tfour\x1b[201~")))
	if got := string(e.buf); got != "one two three four" {
		t.Fatalf("paste = %q", got)
	}
	if e.pos != len(e.buf) {
		t.Fatalf("cursor at %d of %d", e.pos, len(e.buf))
	}
}

// Пустые черновики не копятся в истории: активный остаётся, прочие уходят.
func TestPruneEmptyChats(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")

	s := &store{Version: storeVersion, Current: 3, Chats: []*chat{
		{Name: "a", Msgs: []Message{{Role: "user", Content: "hi"}}},
		{Name: "draft"},
		{Name: "b", Msgs: []Message{{Role: "user", Content: "yo"}}},
		{Name: "active"},
	}}
	s.save()
	if len(s.Chats) != 3 {
		t.Fatalf("chats = %d, want 3", len(s.Chats))
	}
	if s.Current != 2 || s.Chats[s.Current].Name != "active" {
		t.Fatalf("current = %d, %q", s.Current, s.Chats[s.Current].Name)
	}
	if loaded := loadedStore(); len(loaded.Chats) != 3 {
		t.Fatalf("reloaded chats = %d", len(loaded.Chats))
	}
}

// Удаление и перемещение по словам.
func TestEditorWords(t *testing.T) {
	e := &editor{}
	for _, r := range "foo bar baz" {
		e.apply(r)
	}
	e.apply(keyAltBackspace)
	if got := string(e.buf); got != "foo bar " || e.pos != 8 {
		t.Fatalf("first word delete: %q pos %d", got, e.pos)
	}
	e.apply(keyAltBackspace)
	if got := string(e.buf); got != "foo " {
		t.Fatalf("second word delete: %q", got)
	}
	e.apply(keyHome)
	e.apply(keyWordRight)
	if e.pos != 3 {
		t.Fatalf("word right ended at %d", e.pos)
	}
	e.apply(keyAltDelete)
	if got := string(e.buf); got != "foo" {
		t.Fatalf("alt-delete: %q", got)
	}
}

// Экранированный \| — часть ячейки, а не разделитель; лишние ячейки отбрасываются.
func TestSplitRowEscaped(t *testing.T) {
	cells := splitRow("| Таблицы | `\\| a \\| b \\|` | x |")
	if len(cells) != 3 {
		t.Fatalf("escaped pipes split into %d cells: %q", len(cells), cells)
	}
	if !strings.Contains(cells[1], "| a | b |") {
		t.Fatalf("cell lost the pipes: %q", cells[1])
	}
	rows := parseTable([]string{"| a | b |", "|---|---|", "| 1 | 2 | 3 |"})
	if len(rows) != 2 || len(rows[1]) != 2 {
		t.Fatalf("extra cells not dropped: %q", rows)
	}
}

// Код в кавычках печатается буквально: звёздочки и теги в нём не разметка.
func TestInlineCode(t *testing.T) {
	got := stripAnsi(inline("`*` `**` `<div>` `` `код` ``"))
	want := "* ** <div> `код`"
	if got != want {
		t.Fatalf("inline code: %q, want %q", got, want)
	}
}

// Выравнивание из строки-разделителя: ---: вправо, :---: по центру.
func TestTableAlign(t *testing.T) {
	lines := []string{"| Число | Текст |", "| ---: | :---: |", "| 42 | x |"}
	align := tableAlign(lines)
	if string(align) != "rc" {
		t.Fatalf("align = %q", align)
	}
	line := stripAnsi(wrapRowAligned([]string{"42", "x"}, []int{6, 5}, align)[0])
	if !strings.HasPrefix(line, "    42 │") || !strings.HasSuffix(line, "x") {
		t.Fatalf("right/centre padding: %q", line)
	}
}

// Пустая последняя ячейка не оставляет пробел в конце строки.
func TestTableEmptyTail(t *testing.T) {
	line := stripAnsi(wrapRow([]string{"7", "", ""}, []int{3, 4, 5})[0])
	if strings.HasSuffix(line, " ") {
		t.Fatalf("trailing space: %q", line)
	}
}

// Блочный тег разделяет слова, а не склеивает их.
func TestBlockTagSpace(t *testing.T) {
	got := cleanMarkup("<details><summary>Скрытый блок</summary>Внутри</details>")
	if !strings.Contains(got, "Скрытый блок Внутри") {
		t.Fatalf("block tag glued the words: %q", got)
	}
}

// Одиночная звёздочка — символ, а не начало курсива.
func TestStarLiteral(t *testing.T) {
	for _, in := range []string{"2 * 3", "5*5 и всё"} {
		if got := stripAnsi(inline(in)); got != in {
			t.Fatalf("%q renders as %q", in, got)
		}
	}
}

// <https://…> показывается без угловых скобок, в том числе после переноса.
func TestAutoLink(t *testing.T) {
	if got := stripAnsi(inline("<https://example.com/a>")); got != "https://example.com/a" {
		t.Fatalf("autolink: %q", got)
	}
	if got := plainInline("<https://example.com/a>"); strings.Contains(got, "<") {
		t.Fatalf("plain autolink: %q", got)
	}
}

// Запуск не остаётся в пустом черновике, если есть разговоры.
func TestSkipEmptyDraft(t *testing.T) {
	s := &store{Chats: []*chat{
		{Name: "talk", Msgs: []Message{{Role: "user", Content: "hi"}}},
		{Name: emptyChatName},
	}, Current: 1}
	s.skipEmptyDraft()
	if s.Current != 0 {
		t.Fatalf("current = %d, want the chat with messages", s.Current)
	}
	full := &store{Chats: []*chat{{Msgs: []Message{{Role: "user", Content: "hi"}}}}}
	full.skipEmptyDraft()
	if full.Current != 0 {
		t.Fatalf("moved away from a chat that has messages")
	}
}

// Подтверждение закрытия понимает y/yes/да и не понимает мусор.
func TestIsYes(t *testing.T) {
	for _, s := range []string{"y", " Y ", "yes", "Да", "д"} {
		if !isYes(s) {
			t.Fatalf("%q should be yes", s)
		}
	}
	for _, s := range []string{"", "n", "no", "нет", "yep"} {
		if isYes(s) {
			t.Fatalf("%q should not be yes", s)
		}
	}
}

// Номера — позиции по возрастанию: новый чат встаёт в конец и получает следующий.
func TestSessionNumbers(t *testing.T) {
	s := &store{Chats: []*chat{{Name: "a"}, {Name: "b", Msgs: []Message{{Role: "user"}}}}}
	if got := s.add(); got != 2 {
		t.Fatalf("new chat index %d, want 2", got)
	}
	if len(s.Chats) != 3 || s.Current != 2 {
		t.Fatalf("after add: %d chats, current %d", len(s.Chats), s.Current)
	}
	if s.Chats[2].Name != emptyChatName {
		t.Fatalf("new chat name %q", s.Chats[2].Name)
	}
}

// История старых версий переворачивается один раз и больше не трогается.
func TestOldestFirst(t *testing.T) {
	s := &store{Chats: []*chat{{Name: "newest"}, {Name: "middle"}, {Name: "oldest"}}, Current: 0}
	s.normalize()
	if s.Chats[0].Name != "oldest" || s.Chats[2].Name != "newest" {
		t.Fatalf("order: %q .. %q", s.Chats[0].Name, s.Chats[2].Name)
	}
	if s.Current != 2 {
		t.Fatalf("current %d, want 2 (the chat that was first)", s.Current)
	}
	s.normalize()
	if s.Chats[0].Name != "oldest" {
		t.Fatal("second normalize flipped the order again")
	}
}

// Закрытие: активным становится следующий чат, номера сдвигаются.
func TestCloseSession(t *testing.T) {
	s := &store{Chats: []*chat{{Name: "a"}, {Name: "b"}, {Name: "c"}}, Current: 1}
	if closed := s.closeActive(); closed.Name != "b" {
		t.Fatalf("closed %q", closed.Name)
	}
	if len(s.Chats) != 2 || s.Chats[s.Current].Name != "c" {
		t.Fatalf("after close: %d chats, current %d", len(s.Chats), s.Current)
	}
	s.Current = 1
	s.closeActive()
	if s.Current != 0 || s.Chats[0].Name != "a" {
		t.Fatalf("closing the last one: current %d", s.Current)
	}
	one := &store{Chats: []*chat{{Name: "last"}}}
	one.closeActive()
	if len(one.Chats) != 1 || one.Chats[0].Name != emptyChatName {
		t.Fatalf("fresh chat after closing the only one: %v", one.Chats)
	}
}

// Служебная разметка вызова не должна попадать в ответ.
// Маркер собирается из рун: в исходнике он не литерал, иначе его правит редактор.
func TestStripToolMarkup(t *testing.T) {
	mark := marker("calls")
	open := marker("invoke")
	in := "Сделал 2 из 3.\n\n" + mark + "\n" + open + "\n"
	if got := stripToolMarkup(in); got != "Сделал 2 из 3." {
		t.Fatalf("strip: %q", got)
	}
	if got := stripToolMarkup("обычный текст"); got != "обычный текст" {
		t.Fatalf("plain text changed: %q", got)
	}
}

// Одиночные служебные токены убираются и при обычной отрисовке.
func TestSanitizeSpecialToken(t *testing.T) {
	if got := stripAnsi(sanitize("привет" + marker("begin") + " мир")); got != "привет мир" {
		t.Fatalf("token left: %q", got)
	}
}

// marker собирает служебный токен модели: <, U+FF5C, слово, U+FF5C, >.
func marker(word string) string {
	bar := string(rune(0xFF5C))
	return "<" + bar + word + bar + ">"
}

// Инструмент shell запускает команду системной оболочкой и возвращает вывод.
func TestRunShellEcho(t *testing.T) {
	out := runShell(context.Background(), "echo shell-works", 10)
	if !strings.Contains(out, "shell-works") {
		t.Fatalf("shell output: %q", out)
	}
}

// Жирная строка целиком: закрывающие звёздочки не остаются в тексте.
func TestInlineBoldLine(t *testing.T) {
	for _, in := range []string{"**Хронология**", "**Оценка:**", "толстый **жирный** хвост"} {
		got := stripAnsi(inline(in))
		if strings.Contains(got, "*") {
			t.Fatalf("%q rendered as %q", in, got)
		}
	}
	if got := stripAnsi(renderLine("**Хронология**")); got != "Хронология" {
		t.Fatalf("renderLine: %q", got)
	}
}

// --- проверки исправлений после код-ревью ---

// "/imagex" раньше уходил в splitImage и открывал файл "x".
func TestIsImageCommand(t *testing.T) {
	cases := map[string]bool{
		"/image":           true,
		"/image shot.png":  true,
		"/image  shot.png": true,
		"/imagex":          false,
		"/imagefoo.png":    false,
		"/images":          false,
	}
	for text, want := range cases {
		if got := isImageCommand(text); got != want {
			t.Fatalf("isImageCommand(%q) = %v, want %v", text, got, want)
		}
	}
}

// История с картинками после перезапуска приходит из JSON как []any:
// размер реплики должен считаться так же, как у живого []contentPart.
func TestMessageSizeSurvivesJSON(t *testing.T) {
	content := []contentPart{
		{Type: "text", Text: "look"},
		{Type: "image_url", ImageURL: &imageURL{URL: "data:image/png;base64,AAAA"}},
	}
	raw, err := json.Marshal(Message{Role: "user", Content: content})
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	live := messageSize(Message{Role: "user", Content: content})
	loaded := messageSize(restored)
	if live < 20 {
		t.Fatalf("live size = %d, image was not counted", live)
	}
	if loaded != live {
		t.Fatalf("after reload size = %d, want %d", loaded, live)
	}
}

// Размер реплики учитывает серверные шаги и размышления: иначе бюджет
// истории не сходится с тем, что реально уходит в запросе.
func TestMessageSizeCountsExtras(t *testing.T) {
	plain := messageSize(Message{Role: "assistant", Content: "x"})
	withSteps := messageSize(Message{Role: "assistant", Content: "x", ServerToolCalls: json.RawMessage(`[{"index":0}]`)})
	withReasoning := messageSize(Message{Role: "assistant", Content: "x", ReasoningContent: "think"})
	if withSteps <= plain || withReasoning <= plain {
		t.Fatalf("size does not count the extras: plain %d, steps %d, reasoning %d", plain, withSteps, withReasoning)
	}
}

// Вывод shell держится в памяти началом и концом, а середина помечается.
func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{headMax: 10, tailMax: 5}
	if _, err := b.Write([]byte("0123456789ABC")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("DEFGH")); err != nil {
		t.Fatal(err)
	}
	want := "0123456789\n… output cut in the middle …\nDEFGH"
	if got := b.String(); got != want {
		t.Fatalf("capped = %q, want %q", got, want)
	}
	small := &cappedBuffer{headMax: 10, tailMax: 5}
	small.Write([]byte("abc"))
	if got := small.String(); got != "abc" {
		t.Fatalf("short output changed: %q", got)
	}
}

// readSSE: однострочное событие, разбитое на строки, отказ API, битый JSON,
// событие сверх предела и поток без [DONE].
func TestReadSSE(t *testing.T) {
	newResult := func() *streamResult { return newStreamResult() }

	t.Run("single line", func(t *testing.T) {
		res := newResult()
		var got strings.Builder
		stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: [DONE]\n\n"
		if err := readSSE(strings.NewReader(stream), res, func(d string) { got.WriteString(d) }, nil, nil); err != nil {
			t.Fatalf("readSSE: %v", err)
		}
		if got.String() != "hi" || !res.done {
			t.Fatalf("text = %q, done = %v", got.String(), res.done)
		}
	})

	t.Run("split across data lines", func(t *testing.T) {
		res := newResult()
		var got strings.Builder
		stream := "data: {\"choices\":[{\"delta\":\n" +
			"data: {\"content\":\"split\"}}]}\n\n" +
			"data: [DONE]\n\n"
		if err := readSSE(strings.NewReader(stream), res, func(d string) { got.WriteString(d) }, nil, nil); err != nil {
			t.Fatalf("readSSE: %v", err)
		}
		if got.String() != "split" {
			t.Fatalf("text = %q", got.String())
		}
	})

	t.Run("reasoning reaches the callback", func(t *testing.T) {
		res := newResult()
		var got strings.Builder
		stream := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n" +
			"data: [DONE]\n\n"
		if err := readSSE(strings.NewReader(stream), res, nil, nil, func(s string) { got.WriteString(s) }); err != nil {
			t.Fatalf("readSSE: %v", err)
		}
		if got.String() != "thinking" {
			t.Fatalf("reasoning = %q", got.String())
		}
	})

	t.Run("api error", func(t *testing.T) {
		res := newResult()
		stream := "data: {\"error\":{\"message\":\"boom\"}}\n\n"
		err := readSSE(strings.NewReader(stream), res, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		res := newResult()
		stream := "data: {not json\n\n"
		err := readSSE(strings.NewReader(stream), res, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "bad stream chunk") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("too large", func(t *testing.T) {
		res := newResult()
		stream := "data: " + strings.Repeat("x", maxStreamChunk+1024) + "\n\n"
		err := readSSE(strings.NewReader(stream), res, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("no done", func(t *testing.T) {
		res := newResult()
		stream := "data: {\"choices\":[{\"delta\":{\"content\":\"tail\"}}]}\n"
		if err := readSSE(strings.NewReader(stream), res, nil, nil, nil); err != nil {
			t.Fatalf("readSSE: %v", err)
		}
		if res.done {
			t.Fatal("done without [DONE]")
		}
		if err := res.finish(); err == nil {
			t.Fatal("finish accepted a stream without [DONE]")
		}
	})
}

// Сетевой сбой до первого байта ответа ход не губит: запрос повторяется, и
// человек видит, что связь не с первого раза. Сброс соединения здесь тот же
// класс, что таймаут рукопожатия TLS из журнала ошибок.
func TestStreamRetriesTransport(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	c := newClient("sk-test", "deepseek-flash", "high")
	c.base = srv.URL
	c.delay = time.Millisecond
	var notes []string
	c.onRetry = func(next, total int, err error) {
		if err == nil {
			t.Error("retry without a reason")
		}
		notes = append(notes, fmt.Sprintf("%d/%d", next, total))
	}

	var got strings.Builder
	rep, err := c.Stream(context.Background(), []Message{{Role: "user", Content: "q"}},
		func(d string) { got.WriteString(d) }, nil, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got.String() != "hi" || rep.Text != "hi" {
		t.Fatalf("text = %q, reply = %q", got.String(), rep.Text)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2", n)
	}
	if len(notes) != 1 || notes[0] != "2/3" {
		t.Fatalf("retry notes = %v", notes)
	}
}

// Ответ HTTP — не сбой связи: 500 повторять незачем, он ответит так же.
func TestStreamNoRetryOnHTTPError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "server broke", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newClient("sk-test", "deepseek-flash", "high")
	c.base = srv.URL
	c.delay = time.Millisecond
	if _, err := c.Stream(context.Background(), []Message{{Role: "user", Content: "q"}}, nil, nil, nil); err == nil {
		t.Fatal("Stream accepted HTTP 500")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

// Обрыв уже в потоке не повторяется: текст, который успел прийти, сохраняется
// и помечается, а второй запрос не склеивает ответ с первого раза.
func TestStreamNoRetryAfterStreamStarts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"tail\"}}]}\n\n")
	}))
	defer srv.Close()

	c := newClient("sk-test", "deepseek-flash", "high")
	c.base = srv.URL
	c.delay = time.Millisecond
	rep, err := c.Stream(context.Background(), []Message{{Role: "user", Content: "q"}}, nil, nil, nil)
	if !errors.Is(err, errCutOff) {
		t.Fatalf("err = %v, want errCutOff", err)
	}
	if rep == nil || rep.Text != "tail" {
		t.Fatalf("reply = %+v", rep)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

// Отменённый ход не ждёт паузы перед повтором и не отправляет запрос снова.
func TestStreamStopsRetryWhenCancelled(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newClient("sk-test", "deepseek-flash", "high")
	c.base = srv.URL
	c.delay = time.Hour
	c.onRetry = func(next, total int, err error) { cancel() }

	if _, err := c.Stream(ctx, []Message{{Role: "user", Content: "q"}}, nil, nil, nil); err == nil {
		t.Fatal("Stream succeeded without a response")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

// Молчание потока видно человеку и не тянется до общего предела хода.
func TestStreamStallDetected(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release // соединение открыто, но сервер молчит
	}))
	defer srv.Close()
	defer close(release)

	oldIdle, oldNotice, oldRepeat := streamIdle, waitNotice, waitRepeat
	streamIdle, waitNotice, waitRepeat = 2*time.Second, 30*time.Millisecond, 30*time.Millisecond
	defer func() { streamIdle, waitNotice, waitRepeat = oldIdle, oldNotice, oldRepeat }()

	c := newClient("sk-test", "deepseek-flash", "high")
	c.base = srv.URL
	var mu sync.Mutex
	var waits []time.Duration
	c.onWait = func(idle time.Duration) {
		mu.Lock()
		waits = append(waits, idle)
		mu.Unlock()
	}
	started := time.Now()
	rep, err := c.Stream(context.Background(), []Message{{Role: "user", Content: "q"}}, nil, nil, nil)
	if !errors.Is(err, errStreamStalled) {
		t.Fatalf("err = %v, want errStreamStalled", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("stall was detected only after %v", elapsed)
	}
	mu.Lock()
	told := len(waits)
	mu.Unlock()
	if told == 0 {
		t.Fatal("nobody was told that the stream went quiet")
	}
	if rep == nil || rep.Text != "half" {
		t.Fatalf("the text that did arrive was lost: %+v", rep)
	}
}

// Секунды молчания человек читает словами, а не числом секунд.
func TestWaitText(t *testing.T) {
	if got := waitText(45 * time.Second); got != "45 с" {
		t.Fatalf("45 s = %q", got)
	}
	if got := waitText(130 * time.Second); got != "2 мин 10 с" {
		t.Fatalf("130 s = %q", got)
	}
}

// Серверный поиск приходит блоком: заметка видна один раз, повтор того же
// вызова не дублируется.
func TestReadSSEServerCalls(t *testing.T) {
	res := newStreamResult()
	var notes []string
	step := `{"choices":[{"delta":{"server_tool_calls":[{"index":0,"calls":[{"index":0,"id":"srv_1",` +
		`"type":"deepseek_web_search","action":{"type":"search","queries":["a","b"]}` +
		`}]}]}}]}`
	stream := "data: " + step + "\n\n" +
		"data: " + step + "\n\n" +
		"data: [DONE]\n\n"
	if err := readSSE(strings.NewReader(stream), res, nil, func(n string) { notes = append(notes, n) }, nil); err != nil {
		t.Fatalf("readSSE: %v", err)
	}
	if len(notes) != 1 || notes[0] != "search: a · b" {
		t.Fatalf("notes = %v", notes)
	}
	if len(res.server) != 1 {
		t.Fatalf("server calls = %d, want 1", len(res.server))
	}
	var rawSteps []serverStep
	if err := json.Unmarshal(res.serverRaw, &rawSteps); err != nil || len(rawSteps) != 1 {
		t.Fatalf("raw server calls = %s, %v", res.serverRaw, err)
	}
}

// Несколько блоков серверных вызовов не теряются, повтор шага не дублируется,
// а null не превращается в пустой блок.
func TestReadSSEServerCallsMerge(t *testing.T) {
	res := newStreamResult()
	first := `{"choices":[{"delta":{"server_tool_calls":[{"index":0,"calls":[{"index":0,"id":"srv_1",` +
		`"type":"deepseek_web_search","action":{"type":"search","queries":["a"]}}]}]}}]}`
	second := `{"choices":[{"delta":{"server_tool_calls":[{"index":1,"calls":[{"index":0,"id":"srv_2",` +
		`"type":"deepseek_read_url","action":{"type":"read_link","url":"https://example.com"}}]}]}}]}`
	stream := "data: " + first + "\n\n" +
		"data: " + first + "\n\n" +
		"data: " + second + "\n\n" +
		"data: {\"choices\":[{\"delta\":{\"server_tool_calls\":null}}]}\n\n" +
		"data: [DONE]\n\n"
	if err := readSSE(strings.NewReader(stream), res, nil, nil, nil); err != nil {
		t.Fatalf("readSSE: %v", err)
	}
	var steps []serverStep
	if err := json.Unmarshal(res.serverRaw, &steps); err != nil || len(steps) != 2 {
		t.Fatalf("steps = %s, %v", res.serverRaw, err)
	}

	bare := newStreamResult()
	nullChunk := "data: {\"choices\":[{\"delta\":{\"server_tool_calls\":null}}]}\n\ndata: [DONE]\n\n"
	if err := readSSE(strings.NewReader(nullChunk), bare, nil, nil, nil); err != nil {
		t.Fatalf("readSSE: %v", err)
	}
	if bare.serverRaw != nil {
		t.Fatalf("null became a block: %s", bare.serverRaw)
	}
}

// Отказ приходит полем refusal последнего куска и распознаётся как отказ проверки.
func TestReadSSERefusal(t *testing.T) {
	res := newStreamResult()
	stream := `data: {"choices":[{"delta":{"refusal":"messages.1.content.0"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	if err := readSSE(strings.NewReader(stream), res, nil, nil, nil); err != nil {
		t.Fatalf("readSSE: %v", err)
	}
	err := res.finish()
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "messages.1.content.0") {
		t.Fatalf("err = %v", err)
	}
}

// Документированное latest_reminder и серверные веб-тулы есть только у Flash:
// на v4-pro оба запроса отвечают 400.
func TestModelFeatures(t *testing.T) {
	if !supportsReminder("deepseek-flash") || supportsReminder("deepseek-v4-pro") {
		t.Fatal("latest_reminder is a Flash feature: v4-pro answers 400")
	}
	if !supportsWeb("deepseek-flash") || supportsWeb("deepseek-v4-pro") {
		t.Fatal("server web tools are a Flash feature: v4-pro answers 400")
	}
}

// Модель без latest_reminder получает дату обычной репликой, история не меняется.
func TestRemindersAsUser(t *testing.T) {
	msgs := []Message{reminderMessage(), {Role: "user", Content: "hi"}}
	got := remindersAsUser(msgs)
	text, ok := got[0].Content.(string)
	if got[0].Role != "user" || !ok || !strings.HasPrefix(text, "<system-reminder>") {
		t.Fatalf("rewritten = %+v", got[0])
	}
	if msgs[0].Role != "latest_reminder" {
		t.Fatal("the stored history was mutated")
	}
	clean := []Message{{Role: "user", Content: "hi"}}
	if &remindersAsUser(clean)[0] != &clean[0] {
		t.Fatal("history without reminders was copied")
	}
}

// auth.json: нет файла — не ошибка, битый файл — ошибка, права чинятся до 0600.
func TestReadGrantStates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")

	if g, found, err := readGrant(); g != nil || found || err != nil {
		t.Fatalf("missing file: g=%v found=%v err=%v", g, found, err)
	}

	path := configPath("auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := readGrant(); err == nil || !found {
		t.Fatalf("broken file: found=%v err=%v", found, err)
	}

	if err := os.WriteFile(path, []byte(`{"api_key":"sk-test"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	g, found, err := readGrant()
	if err != nil || !found || g.APIKey != "sk-test" {
		t.Fatalf("grant: %+v found=%v err=%v", g, found, err)
	}
	if got := apiKey(); got != "sk-test" {
		t.Fatalf("apiKey = %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("auth.json mode = %o, want 600", perm)
	}
}

// Ключ уходит в Authorization: Bearer, кастомного заголовка больше нет.
func TestAuthHeader(t *testing.T) {
	c := newClient("sk-test", "deepseek-flash", "high")
	req := httptest.NewRequest("POST", apiBase+"/chat/completions", nil)
	c.auth(req)
	if got := req.Header.Get("Authorization"); got != "Bearer sk-test" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := req.Header.Get("x-dsh-auth-token"); got != "" {
		t.Fatalf("stale header %q", got)
	}
}

// Заметка о серверном вызове: запросы поиска и адрес чтения видны человеку.
func TestServerNote(t *testing.T) {
	var search serverCall
	search.Type = "deepseek_web_search"
	search.Action.Type = "search"
	search.Action.Queries = []string{"a", "b"}
	if got := serverNote(search); got != "search: a · b" {
		t.Fatalf("search note = %q", got)
	}

	var read serverCall
	read.Type = "deepseek_read_url"
	read.Action.Type = "read_link"
	read.Action.URL = "https://example.com"
	if got := serverNote(read); got != "read: https://example.com" {
		t.Fatalf("read note = %q", got)
	}
}

// История пишется атомарно, читается обратно, файл 0600 и без .tmp на диске.
func TestSaveLoadStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")

	s := &store{Chats: []*chat{{Name: "chat one", Msgs: []Message{{Role: "user", Content: "hi"}}}}, Current: 0, Version: storeVersion}
	s.save()

	path := configPath("history.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("history not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("history mode = %o, want 600", perm)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	loaded := loadedStore()
	if len(loaded.Chats) != 1 || len(loaded.Chats[0].Msgs) != 1 {
		t.Fatalf("loaded store: %+v", loaded)
	}
}

// Битый history.json не теряется: рядом появляется копия, а работа идёт дальше.
func TestBrokenHistoryIsBackedUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")

	path := configPath("history.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := loadedStore()
	if len(s.Chats) != 1 {
		t.Fatalf("chats = %d, want a fresh one", len(s.Chats))
	}
	copies, err := filepath.Glob(path + ".broken-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 {
		t.Fatalf("backups = %v", copies)
	}
	raw, err := os.ReadFile(copies[0])
	if err != nil || string(raw) != "{oops" {
		t.Fatalf("backup content = %q, err = %v", raw, err)
	}
}

// "chats": [null] раньше ронял normalize разыменованием nil.
func TestDropNilChats(t *testing.T) {
	s := &store{Version: storeVersion, Chats: []*chat{
		nil,
		{Name: "kept", Msgs: []Message{{Role: "user", Content: "hi"}}},
		nil,
	}}
	s.dropNilChats()
	if len(s.Chats) != 1 || s.Chats[0].Name != "kept" {
		t.Fatalf("chats = %+v", s.Chats)
	}
	s.normalize()
}

// Картинка: каталог, текстовый файл под именем .png и файл сверх предела
// отвергаются, а настоящий PNG проходит.
func TestImageSourceRejects(t *testing.T) {
	dir := t.TempDir()
	if _, err := imageSource(dir); err == nil {
		t.Fatal("directory accepted as an image")
	}

	fake := filepath.Join(dir, "fake.png")
	if err := os.WriteFile(fake, []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := imageSource(fake); err == nil {
		t.Fatal("text file accepted because of its extension")
	}

	big := filepath.Join(dir, "big.png")
	if err := os.WriteFile(big, []byte("\x89PNG\r\n\x1a\nx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, maxImageBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := imageSource(big); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized image: %v", err)
	}

	ok := filepath.Join(dir, "ok.png")
	if err := os.WriteFile(ok, []byte("\x89PNG\r\n\x1a\nx"), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := imageSource(ok)
	if err != nil {
		t.Fatalf("valid png: %v", err)
	}
	if !strings.HasPrefix(src, "data:image/png;base64,") {
		t.Fatalf("source = %q", src)
	}
}

// Ссылка на картинку длиннее 8192 символов не пройдёт: такой предел у API.
func TestImageSourceURLLength(t *testing.T) {
	prefix := "https://example.com/"
	long := prefix + strings.Repeat("a", maxImageURL)
	if _, err := imageSource(long); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("long link: %v", err)
	}
	ok := prefix + strings.Repeat("a", maxImageURL-len(prefix))
	if got, err := imageSource(ok); err != nil || got != ok {
		t.Fatalf("link at the limit: %v", err)
	}
}

// Ширина 1 и широкий символ раньше зацикливали перенос: на пустом head
// splitAtWidth возвращал то же слово.
func TestWrapTextNarrow(t *testing.T) {
	done := make(chan []string, 1)
	go func() { done <- wrapText("中文中文", 1) }()
	select {
	case lines := <-done:
		if len(lines) == 0 {
			t.Fatal("no lines")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wrapText did not finish on width 1")
	}
}

// Заголовок проходит инлайн-разметку: звёздочки и кавычки не видны, а адрес
// ссылки не поднимается в верхний регистр.
func TestHeadingMarkup(t *testing.T) {
	got := stripAnsi(renderLine("## **Важно**: `код`"))
	if got != "ВАЖНО: код" {
		t.Fatalf("heading = %q", got)
	}
	link := stripAnsi(renderLine("## см. [док](https://Example.com/x)"))
	if link != "СМ. ДОК" {
		t.Fatalf("heading link = %q", link)
	}
}

// stripAnsi разбирает последовательность целиком, а не до первой «m».
func TestStripAnsiCSI(t *testing.T) {
	if got := stripAnsi("\x1b[2Jhello"); got != "hello" {
		t.Fatalf("CSI clear ate the text: %q", got)
	}
	osc := "\x1b]8;;https://x\x1b\\link\x1b]8;;\x1b\\"
	if got := stripAnsi(osc); got != "link" {
		t.Fatalf("OSC hyperlink = %q", got)
	}
}

// sanitize: OSC закрывается и по ST, а C1-управляющие не проходят.
func TestSanitizeOSCAndC1(t *testing.T) {
	if got := sanitize("a\x1b]0;t\x1b\\b"); got != "ab" {
		t.Fatalf("OSC with ST = %q", got)
	}
	if got := sanitize("a\u009bb"); got != "ab" {
		t.Fatalf("C1 control survived: %q", got)
	}
}

// Огрызок таблицы (одна строка-разделитель) не исчезает из ответа.
func TestTableFragmentVisible(t *testing.T) {
	r := &renderer{table: []string{"|---|---|"}}
	got := captureStdout(t, r.flushTable)
	if !strings.Contains(got, "|---|") {
		t.Fatalf("table fragment lost: %q", got)
	}
}

// Flush печатает незавершённую строку: на этом держится порядок «текст →
// заметка об инструменте», иначе заметки обгоняют текст.
func TestRendererFlushPending(t *testing.T) {
	r := &renderer{}
	r.Write("Сейчас посмотрю")
	got := captureStdout(t, r.Flush)
	if !strings.Contains(got, "Сейчас посмотрю") {
		t.Fatalf("pending text not flushed: %q", got)
	}
}

// Составные эмодзи считаются одним знаком: иначе курсор уезжает внутрь
// кластера, а таблица с эмодзи разъезжается.
func TestDisplayWidthClusters(t *testing.T) {
	cases := map[string]int{
		"e\u0301": 1, // буква с диакритикой
		"👍🏽":      2, // эмодзи с тоном кожи
		"\U0001F468\u200D\U0001F469\u200D\U0001F467": 2, // семья через ZWJ
		"\U0001F1F7\U0001F1FA":                       2, // флаг из пары индикаторов
		"中文":                                         4,
		"abc":                                        3,
	}
	for text, want := range cases {
		if got := displayWidth(text); got != want {
			t.Fatalf("displayWidth(%q) = %d, want %d", text, got, want)
		}
	}
}

// Заметка об инструменте показывает аргумент целиком: длинную команду никто
// не должен видеть обрезанной, а многострочный heredoc — потерянным.
func TestToolNoteKeepsCommand(t *testing.T) {
	long := strings.Repeat("x", 300)
	call := ToolCall{Function: FunctionCall{Name: "shell", Arguments: `{"command":"` + long + `"}`}}
	if got := toolNote(call); !strings.HasSuffix(got, long) {
		t.Fatalf("note = %q", got)
	}
	multi := ToolCall{Function: FunctionCall{Name: "shell", Arguments: `{"command":"line1\nline2"}`}}
	if got := toolNote(multi); !strings.Contains(got, "line2") {
		t.Fatalf("multiline command lost: %q", got)
	}
	empty := ToolCall{Function: FunctionCall{Name: "shell", Arguments: `{}`}}
	if got := toolNote(empty); got != "shell" {
		t.Fatalf("nameless note = %q", got)
	}
}

// Строка вызова инструмента приглушена в терминале — команда не спорит
// яркостью с ответом модели, — а в пайп уходит без ANSI-кодов.
func TestNoteLine(t *testing.T) {
	if got := dimLine("shell: ls", false); got != "shell: ls" {
		t.Fatalf("pipe line = %q", got)
	}
	if got := dimLine("shell: ls", true); got != ansiDim+"shell: ls"+ansiReset {
		t.Fatalf("terminal line = %q", got)
	}
	if got := stripAnsi(noteLine("shell: ls")); got != "  > shell: ls" {
		t.Fatalf("note = %q", got)
	}
}

// Просьба об итоге — отдельная реплика поверх истории, сам чат не меняется.
func TestSummaryRequest(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "hi"}}
	out := summaryRequest(msgs)
	if len(out) != 2 || out[1].Role != "user" {
		t.Fatalf("request = %+v", out)
	}
	if body, _ := out[1].Content.(string); !strings.Contains(body, "tool budget") {
		t.Fatalf("note = %q", body)
	}
	if len(msgs) != 1 {
		t.Fatal("source history changed")
	}
	if note := limitReachedText(10); !strings.Contains(note, "10") {
		t.Fatalf("limit text = %q", note)
	}
}

// Разметка хода: пустая строка ровно на смене «текст ↔ заметка» и перед
// первым блоком, но не внутри блока и не между заметками подряд.
func TestTurnSpacing(t *testing.T) {
	s := &turnSpacing{}
	if !s.beforeText() {
		t.Fatal("first text: no blank line")
	}
	if s.beforeText() {
		t.Fatal("text inside a block: extra blank line")
	}
	if !s.beforeNote() {
		t.Fatal("note after text: no blank line")
	}
	if s.beforeNote() {
		t.Fatal("second note: extra blank line")
	}
	if !s.beforeText() {
		t.Fatal("text after note: no blank line")
	}

	notes := &turnSpacing{}
	if !notes.beforeNote() {
		t.Fatal("first note: no blank line after the prompt")
	}
	if notes.beforeNote() {
		t.Fatal("second note: extra blank line")
	}
	if !notes.beforeText() {
		t.Fatal("text after note: no blank line")
	}
}

// "~/" в пути картинки раскрывается как домашний каталог.
func TestImageSourceTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "pic.png")
	if err := os.WriteFile(path, []byte("\x89PNG\r\n\x1a\nx"), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := imageSource("~/pic.png")
	if err != nil {
		t.Fatalf("tilde path: %v", err)
	}
	if !strings.HasPrefix(src, "data:image/png;base64,") {
		t.Fatalf("source = %q", src)
	}
}

// captureStdout отдаёт всё, что функция напечатала в os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
