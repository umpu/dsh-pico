# dsh-pico

A small DeepSeek agent that lives in your terminal.

![dsh-pico in the terminal: the model list and the command list](docs/demo.jpg)

- **One binary, six builds.** macOS, Linux and Windows on arm64 and amd64; nothing else to install.
- **One key.** A DeepSeek API key, and nothing else to sign in with.
- **Web search and page reading run on DeepSeek's side.** The model searches — several queries at once —
  and opens pages itself, so the client spends no extra round on it and none of it comes off your balance.
- **It can actually do things.** It has your terminal, so it can look through your files, find what is
  eating the disk, tidy up a folder, or run a program and tell you what it printed.
- **It sees images** with `deepseek-flash` (JPEG, PNG, GIF or WebP, up to 20 MB; `deepseek-v4-pro` is
  text-only). Ask it to take a screenshot, look at it, and carry on from what it found.

You still pay for the model itself: replies are billed per token, like any other use of DeepSeek's API
(the whole test run behind this project cost about ¥1). Search and reading are not part of that bill.

Chats are numbered by their position in the list, so numbers shift after `/close`: `/new` starts the
next one, `/list` shows them, `/session N` switches, `/close` closes the current one. A restart returns
to the chat you were in; an empty draft is skipped in favour of the latest chat with messages.

## Install

Download the build for your machine from the
[latest release](https://github.com/umpu/dsh-pico/releases/latest) and put the binary on your `PATH`.
The releases carry the executables themselves — it is one file, there is nothing to unpack.

| System | File |
|---|---|
| macOS, Apple silicon | `dsh-pico_darwin_arm64` |
| macOS, Intel | `dsh-pico_darwin_amd64` |
| Linux, x86-64 | `dsh-pico_linux_amd64` |
| Linux, arm64 | `dsh-pico_linux_arm64` |
| Windows, x86-64 | `dsh-pico_windows_amd64.exe` |
| Windows, arm64 | `dsh-pico_windows_arm64.exe` |

macOS and Linux — fetch it straight into a directory on `PATH` (`~/.local/bin` here):

```sh
curl -L -o ~/.local/bin/dsh-pico \
  https://github.com/umpu/dsh-pico/releases/latest/download/dsh-pico_darwin_arm64
chmod +x ~/.local/bin/dsh-pico
```

Swap `darwin_arm64` for your row above. On Windows, download
`dsh-pico_windows_amd64.exe` (or `_arm64`), rename it to `dsh-pico.exe`, and put it in a folder on `%PATH%`.

### Versions

A release is named by the date in GMT and a counter within that day: `2026-12-26.01`, then `.02`, `.03`,
and a new day starts again at `.01`. The names grow with time, so a folder of saved builds sorts by name —
oldest first ascending, newest first descending.

Only one release exists at a time: publishing a build removes the previous release and its tag, so there
is nothing to choose from and nothing to keep in sync. The files inside keep their plain names, which is
what makes `/releases/latest/download/<name>` a link that never changes; save a build under the release
name (`curl -o dsh-pico_2026-12-26.01 …`) if you keep a folder of them.

From source, with Go 1.21 or newer:

```sh
git clone https://github.com/umpu/dsh-pico
cd dsh-pico
go build -o dsh-pico .
```

There is also a Homebrew tap and an npm package that fetch the same release files:

```sh
brew install umpu/tap/dsh-pico
npm install -g dsh-pico
```

## The API key

The key is the only way in.

```sh
dsh-pico login
```

Paste a key from [platform.deepseek.com/api_keys](https://platform.deepseek.com/api_keys); the prompt does
not echo it. The key is checked against `GET /models` before it is saved to `auth.json`, which only you
can read. `dsh-pico logout` forgets it. The account needs a positive balance — model calls are charged
per token; search and page reading are not.

## Images

```
[Session 1] › /image ~/Desktop/error.png what does this traceback say?
```

A file on your disk (JPEG, PNG, GIF or WebP, up to 20 MB; a leading `~/` is expanded) goes with the
question; a link is opened by DeepSeek. Only `deepseek-flash` reads images.

## Usage

```
dsh-pico            start the chat
dsh-pico login      save a DeepSeek API key
dsh-pico logout     forget the API key
dsh-pico help       usage
```

In the chat: `/new` starts a chat, `/list` shows them, `/session N` switches, `/close` closes the current
one (asking first if it has messages), `/model` picks the model and how hard it thinks,
`/image <path|url> [question]` attaches a picture, `/login` saves an API key, `/help` lists everything,
`/exit` (also `/quit`, `/q`, Ctrl-C) leaves.

The prompt line has an editor: arrows and Home/End move the cursor, Option+Backspace or Ctrl-W deletes a
word, Ctrl-U clears to the start of the line and Ctrl-K to its end. Pasted text stays on one input line.
In Terminal.app turn on Settings → Profiles → Keyboard → "Use Option as Meta key" for the word keys.

<details>
<summary>For developers</summary>

Standard library only, no dependencies. Linux builds are static; macOS links only the system libraries.
It builds for macOS, Linux and Windows on arm64 and amd64.

| | macOS, Linux | Windows |
|---|---|---|
| `shell` tool | `bash -lc` in its own process group, killed with `SIGKILL` on timeout | `powershell -NoProfile -NonInteractive -Command`, killed with `taskkill /T /F` |
| Terminal width | `ioctl(TIOCGWINSZ)` | `GetConsoleScreenBufferInfo` |
| Colours | native | `SetConsoleMode` turns on virtual terminal processing |
| Typing | built-in editor: arrows, Home/End, Option+Backspace by words | the console's own line editing |

The client declares one function of its own, `shell`, and nothing else: searching and reading pages is left
to DeepSeek's side. On `deepseek-flash` the request carries `{"type": "deepseek_web_search"}` and
`{"type": "deepseek_read_url"}`; they are not functions, so the model cannot list them among its tools and
used to answer that it had no web search while searching through them. The environment line therefore names
them when they are declared:
`Server-side tools deepseek_web_search and deepseek_read_url are available in this request.` On
`deepseek-v4-pro` the same request answers 400, so there the pair is not declared, the line does not
mention it, and the model has `shell` alone.

`shell` takes `workdir`, `env` and `stdin` next to the command, so the model stops papering over them with
`cd`, `export` and heredocs, which look different in bash and in powershell. An `env` entry replaces the
inherited variable of the same name instead of adding a second copy — two copies of one key leave the
winner to libc, and the override silently does nothing. `max_output_bytes` raises the output limit for one
call: two thirds from the start, the rest from the end, at most 60000. It and the web calls of one
answer run at the same time, and their results come back in the order the model asked.

Output that reaches the model is stripped of escape codes and has runs of identical lines collapsed to
one with a `×N` count; a command that failed, timed out or was cancelled is prefixed with a line
`[exit status 2 · 1.4 KB · 300ms]` — a successful one gets no prefix at all.

Steps of the server-side tools stay in the history and travel back unchanged on flash: the text of a page
it read sits in their `signature`, so later steps still have it. A model without those tools gets them
stripped from the request.

Two runtime facts travel with every request, as in DeepSeek Harness: a system line
`Current working directory: "…".` and, directly before each question, a `latest_reminder` message
`2026-12-25,Friday,,Web,English` — the documented role, which the API takes only in that position.
`deepseek-v4-pro` does not take it, nor `title`, nor the web tools, so on that model the same line goes
as an ordinary user message. Without the reminder the model counts "yesterday" from its own
training-time date. While it thinks, the status line shows the last finished thought from its reasoning,
changing no more than once a second. A list of sources is not printed: the answer carries its own links.
When the content check refuses an answer, the client names what was blocked instead of showing an empty
reply, and the finished steps of that turn stay in the history. An answer cut off by the length limit or
by a dropped stream is kept as far as it came, with a note that it ends there; an answer that comes back
empty and without tool calls is asked for once more before the client says so in words. Errors are
appended to `errors.log` next to the history, because the terminal's stderr is gone once the window
closes.

Files on disk:

| Path | Contents |
|---|---|
| `~/Library/Application Support/dsh-pico/` (macOS), `$XDG_CONFIG_HOME/dsh-pico/` (Linux, usually `~/.config/dsh-pico`), `%AppData%\dsh-pico\` (Windows) | App directory |
| `history.json` | Chats and messages, the active chat, the chosen model and effort, `0600` |
| `auth.json` | The API key, `0600` |
| `errors.log` | One timestamped line per failed request, `0600` |

Files:

| File | Role |
|---|---|
| `main.go` | Command line, sessions, REPL, settings |
| `client.go` | Chat Completions streaming, server tool calls, image parts |
| `tools.go` | Tool schemas, execution, one question per turn |
| `login.go` | API key: prompt, check, storage |
| `context.go` | Runtime facts: the working directory and the dated reminder |
| `markdown.go` | Markdown for the terminal: tables, lists, code, escaping |
| `terminal.go` | Line editor and the "thinking" line |
| `platform_unix.go` | Raw mode, termios ioctls and window width on macOS and Linux |
| `platform_other.go` | Raw-mode fallback where termios is unavailable |
| `console_windows.go` | ANSI (`SetConsoleMode`) and window width on Windows |
| `console_other.go`, `terminal_size_other.go` | No-op ANSI setup and width fallback elsewhere |
| `proc_unix.go`, `proc_windows.go` | Shell and process-tree kill |
| `main_test.go` | SSE parsing, tool notes, markdown, editor, shell, storage, images |
| `go.mod` | Module `dsh-pico`, Go 1.21 |
| `LICENSE`, `.gitignore` | MIT; the built binary and local state stay out of git |
| `docs/demo.jpg` | The screenshot above |
| `.github/workflows/release.yml` | CI: vet, tests, six builds, release on `YYYY-MM-DD.NN` tags; the previous release is deleted |

### Limits

| What | Value |
|---|---|
| Model calls per question | 12 with tools, then one summary request |
| One question | 10 minutes |
| `shell` command | 120 s by default, 300 s at most |
| `shell` output the model sees | first 20 000 and last 10 000 bytes |
| History sent in one request | 2 400 000 bytes |
| One stream event | 8 MB |
| Image file | 20 MB |
| Image link | 8 192 characters |

Set `DSH_DEBUG=1` to print token usage after every answer. `dsh-pico render` is an internal command: it
pipes Markdown from stdin through the terminal renderer.

### Security

The `shell` tool runs commands with your permissions and without a sandbox — that is the point of it,
and also the main risk. There is no confirmation step: the command is printed as it starts and executes
immediately, and its output (including anything sensitive that lands in it) is sent back to the model as
a tool message. Web search and page reading happen on DeepSeek's side, and the pages the model opens end
up in its context as untrusted input. Run the binary where you would run your own shell, in a directory
you are willing to expose.

</details>

## License

MIT.
