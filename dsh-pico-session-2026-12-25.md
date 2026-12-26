# dsh-pico: сессия 2026-12-25 — сверка с API DeepSeek, правки, выкатка

Итог работы над `/Users/tahoe/Projects/dsh-micro` (модуль `dsh-pico`).
Коммит: `17f2b6c` («Follow the DeepSeek API contract for reminders, web steps and refusals»),
запушен в `origin/main` (`git@github.com:umpu/dsh-pico.git`).

## Что проверяли

Сверяли поведение клиента с официальной документацией DeepSeek (`api-docs.deepseek.com`):
`api/create-chat-completion`, `guides/latest_reminder`, `guides/web_tools`, `guides/thinking_mode`,
`guides/tool_calls`, `guides/vision`, `guides/conversation_title`, `guides/safety`,
`guides/multi_round_chat`, `quick_start/pricing`.

Страницы скачивались в markdown-виде через `curl`; `b24-cowork-code-cli research` на платформе
отключён (503 `FEATURE_NOT_ENABLED`), поэтому использовались `search` и сами документы.

## Найденные расхождения и что сделано

| Расхождение | Правка |
|---|---|
| Дата уходила как `role: user` + `<system-reminder>…</system-reminder>` и **после** вопроса | `context.go`: роль `latest_reminder`, голая строка `2026-12-25,Friday,,Web,English`; `tools.go`: ставится **перед** вопросом |
| `latest_reminder` не поддерживается на `deepseek-v4-pro` (ответ 400) | `main.go`: признак `Reminder` у модели; `client.go`: для v4-pro дата переписывается в обычную user-реплику с обёрткой |
| `server_tool_calls` (шаги поиска и чтения страниц) терялись | `client.go`: `Message.ServerToolCalls` как `json.RawMessage`, уходит обратно байт в байт; блоки сливаются по шагам, повтор не дублируется, `null` не превращается в блок; для модели без веб-инструментов шаги вырезаются из запроса |
| `refusal` не читался, `content_filter` откатывал весь ход | `client.go`: `errRefused` с причиной из `delta.refusal`; `tools.go`: ход не откатывается, при обрыве на `tool` закрывается репликой; отказ в итоговом запросе больше не выдаётся за «лимит шагов» |
| Ссылка на картинку не проверялась | `client.go`: больше 8192 **символов** — ошибка на клиенте |
| `reasoning_content` не входил в бюджет истории | `tools.go`: учтён в `messageSize` |
| Пустой ответ модели сохранялся как пустая реплика | пустой ответ без вызовов в историю не пишется, ход просит ответ ещё раз; если и второй раз пусто — говорится словами |
| Ответ, обрезанный по длине или оборванный поток, выбрасывался | `errCutOff`: текст сохраняется и показывается с пометкой `_(the answer ends here: the stream was cut off)_`; ход не падает |
| Ошибки жили только в stderr и исчезали с окном терминала | `main.go`: `logError` дописывает строку в `errors.log` рядом с `history.json` |
| Ход нельзя было проверить без сети | `runTurn` принимает интерфейс `modelClient`; добавлены тесты |

## Живые доказательства (реальные запросы к API)

- Дата документированной ролью перед вопросом → `200`, ответ `"2026-12-25"`.
- Та же дата **после** вопроса → `400`:
  `a message with role 'latest_reminder' must be immediately followed by a message with role 'user'`.
- `v4-pro` + веб-инструменты / `title` → `400`:
  `The server-side tool calls (deepseek_web_search, deepseek_read_url) and the title generation feature are unavailable for model deepseek-v4-pro`; с одним `shell` — `200`.
- `v4-pro` с `latest_reminder` в истории → `400`:
  `The latest_reminder message is unavailable for model deepseek-v4-pro`.
- Чтение `https://example.com`: ответ **с** `server_tool_calls` — «It said the domain is for illustrative
  examples…»; **без** них — «I didn't actually read example.com, so I can't say what that page said».
- После поиска на Flash переключение на `v4-pro` через клиент → `200` (`"Hi"`).
- Полный ход `runTurn` с `shell`: ответ `"It printed \`dsh-live\`."`, история
  `latest_reminder, user, assistant, tool, assistant`.
- Обрезка по длине (`max_tokens: 20`): `finish_reason="length"`, текст
  «The sea is the world's oldest mirror…» сохраняется, ошибка классифицируется как `errCutOff`.

## Разбор жалоб

**Пустой ответ при поиске.** В `history.json` чат «ECC поправка» (184 сообщения, работа ночью — в выводах
метки `04:27`) содержит ровно одно assistant-сообщение без текста **и без вызовов** (`msgs[116]`).
Значит модель закончила ответ пустым `content` — не сеть и не откат. Пустой assistant **с** `tool_calls`
(модель просит инструмент) — норма, таких в том же чате десятки.

**«End of fail» / падение на длинном ответе.** Отчётов о падении `dsh-pico` в
`~/Library/Logs/DiagnosticReports` нет; паники в сетевом пути кода нет. Ни один сохранённый чат не
обрывается на `user`/`tool`, то есть следов отката в истории не осталось — при ошибке клиент откатывал
ход и стирал след. Наиболее вероятно: `finish_reason: length` («answer was cut off by the length limit»)
или обрыв потока («response ended before [DONE]») — оба случая теперь сохраняют текст. Для будущих
разборов добавлен `errors.log`.

**Отдельно про `panic: locale.c: 4486: Could not change LC_CTYPE locale to C.UTF-8, errno=9`.**
Это **Perl** (`shasum`, `perl`) под `LANG=C.UTF-8` на macOS, а не dsh-pico. Воспроизводится двумя
командами:

```sh
LANG=C.UTF-8 LC_CTYPE=C.UTF-8 perl -e "print 1"
LANG=C.UTF-8 LC_CTYPE=C.UTF-8 shasum -a 256 /etc/hosts
```

У dsh-pico та же среда безопасна: 5 запусков `dsh-pico help | head -3` на MacBook Air без ошибок.

## Проверки

```
gofmt -l .            # пусто
go vet ./...          # ок
go test -count=1 ./...      # ok
go test -race -count=1 ./... # ok
```

Новые тесты: роль и позиция напоминания, `server_tool_calls` (слияние блоков, `null`, сохранение и
повтор в запросе), отказ и обрыв (сохранение текста, откат при неполных вызовах), пустой ответ с
повтором и без, размер реплики, фильтр для v4-pro, лимит ссылки на картинку, журнал ошибок.

Не проверено живьём: сам повтор при пустом ответе (намеренно не воспроизводится) и ветка `refusal`
(нет безопасного способа вызвать блокировку) — покрыты юнит-тестами на чанках в формате API.

## Состояние машин

| Машина | Что сделано |
|---|---|
| этот MacBook Pro (darwin/amd64) | собрано из `17f2b6c` (`vcs.revision` в buildinfo), установлено в `~/.local/bin/dsh-pico`, прежняя версия — `~/.local/bin/dsh-pico.prev`; `dsh-pico render` работает |
| macbookair (darwin/arm64, `mba-sequoia`) | arm64-сборка скопирована и установлена в `~/.local/bin/dsh-pico`, sha256 совпадает с локальной arm64-сборкой (`77d1894…`), прежняя — `dsh-pico.prev`; `render` работает |
| p8h61 | **не обновлён**: `ssh: connect to host p8h61 port 22: Operation timed out` — обновить, когда будет на связи |

Обновление ставилось из исходников: `go build -trimpath` (amd64 нативно, arm64 через
`GOOS=darwin GOARCH=arm64`). Тег/релиз не выпускался — только пуш в `main`.

## Заметки на будущее

- Ограничение контекста модели — 1M токенов; бюджет истории 2,4 МБ (~600K токенов) под него подходит,
  менять не нужно.
- `latest_reminder` — это фича Flash: на v4-pro нет ни её, ни `title`, ни веб-инструментов.
- `errors.log` появится при первом реальном сбое запроса; смотреть рядом с `history.json`:
  `~/Library/Application Support/dsh-pico/`.
- `DSH_DEBUG=1` по-прежнему печатает расход токенов после каждого ответа.
- Живые проверки этой сессии израсходовали небольшое количество токенов на ключе пользователя
  (несколько десятков коротких запросов).
