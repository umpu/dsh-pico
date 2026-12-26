package main

// terminal.go — чтение строки: в терминале с движением курсора стрелками
// и правкой по месту, в пайпе — обычное чтение до перевода строки.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// stdinReader — общий буфер ввода: пайп и терминал читаются из него.
var stdinReader = bufio.NewReaderSize(os.Stdin, 64*1024)

// errInterrupted — Ctrl-C во время ввода строки.
var errInterrupted = errors.New("interrupted")

// keys — клавиши без символа: отрицательные значения не пересекаются с рунами.
const (
	keyUnknown rune = -1 - iota
	keyLeft
	keyRight
	keyUp
	keyDown
	keyHome
	keyEnd
	keyDelete
	keyCtrlU
	keyCtrlK
	keyCtrlW
	keyCtrlL
	keyCtrlC
	keyCtrlD
	keyBackspace
	keyWordLeft
	keyWordRight
	keyAltBackspace
	keyAltDelete
	keyPasteStart
	keyPasteEnd
)

// stdinIsTTY — ввод идёт с терминала, а не из пайпа или файла.
func stdinIsTTY() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// splitPrompt отделяет пустые строки перед приглашением: их печатают один раз,
// а перерисовка трогает только последнюю строку — иначе ввод уезжает вниз.
func splitPrompt(prompt string) (head, tail string) {
	if i := strings.LastIndexByte(prompt, '\n'); i >= 0 {
		return prompt[:i+1], prompt[i+1:]
	}
	return "", prompt
}

// readLine печатает приглашение и возвращает строку без перевода строки.
func readLine(prompt string) (string, error) {
	head, tail := splitPrompt(prompt)
	fmt.Print(head)
	prompt = tail
	if !stdinIsTTY() {
		return readPlain(prompt)
	}
	restore, err := makeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return readPlain(prompt)
	}
	defer restore()
	// Bracketed paste: терминал сам сообщает, что текст вставлен, иначе
	// многострочная вставка уходила бы несколькими запросами.
	fmt.Print("\x1b[?2004h")
	defer fmt.Print("\x1b[?2004l")
	e := &editor{prompt: prompt, width: visibleWidth(prompt)}
	fmt.Print(prompt)
	return e.run()
}

// readPlain читает строку без правки: пайп, файл или терминал без termios.
func readPlain(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := stdinReader.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// editor — строка ввода с курсором.
type editor struct {
	prompt string
	width  int // ширина приглашения в клетках
	buf    []rune
	pos    int // курсор: сколько рун слева
	drawn  int // сколько физических строк заняла прошлая отрисовка
}

// run читает клавиши, пока не нажат Enter.
func (e *editor) run() (string, error) {
	for {
		key, err := readKey(stdinReader)
		if err != nil {
			return "", err
		}
		done, line, err := e.apply(key)
		if done || err != nil {
			return line, err
		}
		if key == keyPasteStart {
			e.readPaste(stdinReader)
			e.redraw()
			continue
		}
		// Вставку обрабатываем пачкой: одна перерисовка на всё, что уже пришло.
		for stdinReader.Buffered() > 0 {
			key, err := readKey(stdinReader)
			if err != nil {
				break
			}
			if done, line, err = e.apply(key); done || err != nil {
				return line, err
			}
		}
		e.redraw()
	}
}

// readPaste читает вставленный блок до ESC[201~. Редактор однострочный,
// поэтому переводы строк и табуляции становятся пробелами: иначе вставка
// кода уходила бы отдельными запросами без просмотра.
func (e *editor) readPaste(r *bufio.Reader) {
	lastEnter := false
	for {
		key, err := readKey(r)
		if err != nil || key == keyPasteEnd {
			return
		}
		switch {
		case key == keyEnter:
			// CRLF приходит теми же двумя байтами, что и одиночный Enter:
			// повтор подряд — это один перевод строки.
			if !lastEnter {
				e.insert(' ')
			}
			lastEnter = true
		case key == '\t':
			e.insert(' ')
			lastEnter = false
		case key >= 0x20:
			e.insert(key)
			lastEnter = false
		}
	}
}

// apply выполняет одну клавишу. Возвращает true, когда строка готова.
func (e *editor) apply(key rune) (bool, string, error) {
	switch key {
	case keyEnter:
		fmt.Print("\r\n")
		return true, string(e.buf), nil
	case keyCtrlC:
		fmt.Print("\r\n")
		return true, "", errInterrupted
	case keyCtrlD:
		if len(e.buf) == 0 {
			fmt.Print("\r\n")
			return true, "", io.EOF
		}
	case keyBackspace:
		if e.pos > 0 {
			e.buf = append(e.buf[:e.pos-1], e.buf[e.pos:]...)
			e.pos--
		}
	case keyDelete:
		if e.pos < len(e.buf) {
			e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
		}
	case keyLeft:
		if e.pos > 0 {
			e.pos--
		}
	case keyRight:
		if e.pos < len(e.buf) {
			e.pos++
		}
	case keyHome:
		e.pos = 0
	case keyEnd:
		e.pos = len(e.buf)
	case keyCtrlU:
		e.buf = append([]rune{}, e.buf[e.pos:]...)
		e.pos = 0
	case keyCtrlK:
		e.buf = e.buf[:e.pos]
	case keyCtrlW, keyAltBackspace:
		start := wordStart(e.buf, e.pos)
		e.deleteRange(start, e.pos)
		e.pos = start
	case keyAltDelete:
		e.deleteRange(e.pos, wordEnd(e.buf, e.pos))
	case keyWordLeft:
		e.pos = wordStart(e.buf, e.pos)
	case keyWordRight:
		e.pos = wordEnd(e.buf, e.pos)
	case keyCtrlL:
		fmt.Print("\x1b[H\x1b[2J")
	case keyUp, keyDown, keyUnknown, keyPasteStart, keyPasteEnd:
		// Истории и прочих сочетаний пока нет.
	case keyTab:
		e.insert(' ')
	default:
		if key >= 0x20 {
			e.insert(key)
		}
	}
	return false, "", nil
}

// deleteRange вырезает руны [from, to).
func (e *editor) deleteRange(from, to int) {
	e.buf = append(e.buf[:from], e.buf[to:]...)
}

// wordStart — начало слова слева от курсора: пробелы по пути пропускаются.
func wordStart(buf []rune, pos int) int {
	i := pos
	for i > 0 && unicode.IsSpace(buf[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(buf[i-1]) {
		i--
	}
	return i
}

// wordEnd — конец слова справа от курсора.
func wordEnd(buf []rune, pos int) int {
	i := pos
	for i < len(buf) && unicode.IsSpace(buf[i]) {
		i++
	}
	for i < len(buf) && !unicode.IsSpace(buf[i]) {
		i++
	}
	return i
}

// insert вставляет руну в позицию курсора.
func (e *editor) insert(key rune) {
	e.buf = append(e.buf, 0)
	copy(e.buf[e.pos+1:], e.buf[e.pos:len(e.buf)-1])
	e.buf[e.pos] = key
	e.pos++
}

// redrawMax — с какой длины строку перестаём перерисовывать целиком.
const redrawMax = 2000

// redraw стирает всё, что заняла прошлая отрисовка, печатает строку заново и
// возвращает курсор на место. Строка может занимать несколько физических
// строк: чистятся все, иначе над вводом остаются обрывки старого текста.
func (e *editor) redraw() {
	if len(e.buf) > redrawMax {
		fmt.Printf("\r\x1b[K%s… %d символов", e.prompt, len(e.buf))
		e.drawn = 1
		return
	}
	width := terminalWidth()
	if width <= 0 {
		width = 80
	}
	if e.drawn > 1 {
		fmt.Printf("\x1b[%dA", e.drawn-1)
	}
	fmt.Print("\r\x1b[J" + e.prompt + string(e.buf))

	before := e.width + displayWidth(string(e.buf[:e.pos]))
	total := e.width + displayWidth(string(e.buf))
	lastRow, curRow := total/width, before/width
	e.drawn = lastRow + 1
	if lastRow > curRow {
		fmt.Printf("\x1b[%dA", lastRow-curRow)
	}
	fmt.Print("\r")
	if col := before % width; col > 0 {
		fmt.Printf("\x1b[%dC", col)
	}
}

// keyTab — табуляция: вставляем пробел, чтобы ширина строки считалась честно.
const keyTab rune = '\t'

// keyEnter — Enter: строка готова.
const keyEnter rune = '\r'

// readKey читает одну клавишу: руну или код специальной клавиши.
func readKey(r *bufio.Reader) (rune, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	switch b {
	case 0x1b:
		if r.Buffered() == 0 {
			// Одиночный Esc: не ждём следующую клавишу, иначе она пропадёт.
			return keyUnknown, nil
		}
		return readEscape(r)
	case '\r', '\n':
		return keyEnter, nil
	case 0x7f, 0x08:
		return keyBackspace, nil
	case 0x01:
		return keyHome, nil
	case 0x03:
		return keyCtrlC, nil
	case 0x04:
		return keyCtrlD, nil
	case 0x05:
		return keyEnd, nil
	case 0x0b:
		return keyCtrlK, nil
	case 0x0c:
		return keyCtrlL, nil
	case 0x15:
		return keyCtrlU, nil
	case 0x17:
		return keyCtrlW, nil
	case '\t':
		return keyTab, nil
	}
	if b < utf8.RuneSelf {
		return rune(b), nil
	}
	buf := []byte{b}
	for len(buf) < utf8.UTFMax && !utf8.FullRune(buf) {
		next, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		buf = append(buf, next)
	}
	key, _ := utf8.DecodeRune(buf)
	return key, nil
}

// readEscape разбирает ESC-последовательность стрелок и служебных клавиш.
func readEscape(r *bufio.Reader) (rune, error) {
	b, err := r.ReadByte()
	if err != nil {
		return keyUnknown, err
	}
	// Option-сочетания macOS: Option+Backspace — это ESC и DEL, Option+B/F — ESC и буква.
	switch b {
	case 0x7f, 0x08:
		return keyAltBackspace, nil
	case 'b', 'B':
		return keyWordLeft, nil
	case 'f', 'F':
		return keyWordRight, nil
	case 'd', 'D':
		return keyAltDelete, nil
	case '[', 'O':
	default:
		return keyUnknown, nil
	}
	var params []byte
	for {
		c, err := r.ReadByte()
		if err != nil {
			return keyUnknown, err
		}
		if c >= 0x40 && c <= 0x7e {
			// ESC[1;3C и ESC[1;3D — стрелки с Option: по словам.
			word := string(params) == "1;3"
			switch c {
			case 'A':
				return keyUp, nil
			case 'B':
				return keyDown, nil
			case 'C':
				if word {
					return keyWordRight, nil
				}
				return keyRight, nil
			case 'D':
				if word {
					return keyWordLeft, nil
				}
				return keyLeft, nil
			case 'H':
				return keyHome, nil
			case 'F':
				return keyEnd, nil
			case '~':
				switch string(params) {
				case "1", "7":
					return keyHome, nil
				case "4", "8":
					return keyEnd, nil
				case "3":
					return keyDelete, nil
				case "3;3":
					return keyAltDelete, nil
				case "200":
					return keyPasteStart, nil
				case "201":
					return keyPasteEnd, nil
				}
			}
			return keyUnknown, nil
		}
		params = append(params, c)
	}
}

// --- индикатор ожидания -----------------------------------------------------
// Пока модель думает, в одной строке крутится спиннер и идут секунды.
// Строка стирается, когда пошёл текст ответа или вызов инструмента.
// Только в терминале.

// spinnerFrames — кадры спиннера.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// indicator — строка ожидания под приглашением: спиннер, этап и секунды.
// Строка гаснет на текст и заметки и загорается снова, когда приходит
// следующий этап: один и тот же индикатор живёт весь ход.
type indicator struct {
	mu      sync.Mutex
	start   time.Time
	stop    chan struct{}
	done    chan struct{}
	running bool
	status  string    // этап, который виден сейчас
	pending string    // этап, который просится на экран
	shownAt time.Time // когда status сменился в последний раз
}

// newIndicator заводит индикатор, но только для терминала.
func newIndicator() *indicator {
	if !isTTY() {
		return nil
	}
	return &indicator{start: time.Now()}
}

// wake запускает перерисовку, если она ещё не идёт.
func (in *indicator) wake() {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.running {
		return
	}
	in.stop = make(chan struct{})
	in.done = make(chan struct{})
	in.running = true
	go in.run(in.stop, in.done)
}

// run перерисовывает строку, пока её не остановят.
func (in *indicator) run(stop, done chan struct{}) {
	defer close(done)
	frame := 0
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for {
		in.draw(spinnerFrames[frame%len(spinnerFrames)])
		frame++
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// setStatus предлагает новый этап для строки. На экран он попадёт не раньше
// чем через секунду после предыдущего, чтобы текст не мельтешил, и разбудит
// индикатор, если тот погас на предыдущем тексте или заметке.
func (in *indicator) setStatus(text string) {
	if in == nil || text == "" {
		return
	}
	in.mu.Lock()
	if text != in.status {
		in.pending = text
	}
	in.mu.Unlock()
	in.wake()
}

// draw печатает текущее состояние в одной строке.
func (in *indicator) draw(frame string) {
	in.mu.Lock()
	if in.pending != "" && time.Since(in.shownAt) >= time.Second {
		in.status, in.pending, in.shownAt = in.pending, "", time.Now()
	}
	text := in.status
	in.mu.Unlock()
	if text == "" {
		text = "думает"
	}
	line := fmt.Sprintf("%s %s%s… %d с", frame, ansiDim, text, int(time.Since(in.start).Seconds()))
	fmt.Print("\r\x1b[K" + line + ansiReset)
}

// finish гасит строку индикатора: она вернётся, когда придёт следующий этап.
func (in *indicator) finish() {
	if in == nil {
		return
	}
	in.mu.Lock()
	if !in.running {
		in.mu.Unlock()
		return
	}
	close(in.stop)
	done := in.done
	in.running = false
	// Этап сбрасывается: после заметки или текста старая мысль не висит.
	in.status, in.pending, in.shownAt = "", "", time.Time{}
	in.mu.Unlock()
	<-done
	fmt.Print("\r\x1b[K")
}
