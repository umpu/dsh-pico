package main

// markdown.go — Markdown в ANSI для терминала. Модель отвечает Markdown, а
// консоль разметку не понимает: звёздочки видны как звёздочки. Рендер
// построчный: строки копятся до перевода строки, таблицы — целым блоком
// с переносом ячеек по словам. В пайп уходит исходный текст без ANSI.

import (
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiItalic = "\x1b[3m"
	ansiCode   = "\x1b[38;5;81m" // инлайн-код: 256-цветный циан, без фона
	ansiDim    = "\x1b[2m"
)

// brTag — перенос строки внутри ячейки таблицы: модель пишет <br>, <br/> или <br />.
var brTag = regexp.MustCompile(`(?i)<br\s*/?>`)

// imageTag — ![alt](адрес): картинки в терминале не рисуем, убираем.
var imageTag = regexp.MustCompile(`!\[[^\]]*\]\([^)\s]+\)`)

// linkTag — [текст](адрес): остаётся текст, адрес показываем, если текст пуст.
var linkTag = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)\)`)

// autoLink — <https://…>: угловые скобки вокруг адреса не показываем.
var autoLink = regexp.MustCompile(`<((?:https?|mailto):[^>\s]+)>`)

// specialToken — служебный токен модели вида <｜｜DSML｜｜>: он не для показа.
var specialToken = regexp.MustCompile(`<｜[^｜]*｜>`)

// blockTag — теги, на месте которых нужен пробел: без него соседние слова склеятся.
var blockTag = regexp.MustCompile(`(?i)</?(div|p|details|summary|section|article|li|ul|ol|tr|td|th|h[1-6])\b[^>]*>`)

// htmlTag — любой простой HTML-тег, кроме уже обработанного <br>.
var htmlTag = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)

// strikeTag — ~~зачёркнутый~~: остаётся текст.
var strikeTag = regexp.MustCompile(`~~([^~]+)~~`)

// hrLine — горизонтальная линия из дефисов, звёздочек или подчёркиваний.
var hrLine = regexp.MustCompile(`^\s*(-\s*){3,}$|^\s*(\*\s*){3,}$|^\s*(_\s*){3,}$`)

// renderer собирает куски ответа и печатает готовые строки.
type renderer struct {
	buf     strings.Builder
	table   []string
	inFence bool
}

// isTTY — вывод идёт в терминал, а не в пайп или файл.
func isTTY() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// newRenderer отдаёт рендер только для терминала.
func newRenderer() *renderer {
	if !isTTY() {
		return nil
	}
	return &renderer{}
}

// noteLine — строка о вызове инструмента: в терминале приглушена, чтобы
// команда не спорила яркостью с ответом модели, а в пайп уходит без ANSI.
func noteLine(note string) string {
	return dimLine("  > "+note, isTTY())
}

// dimLine приглушает строку для терминала, а в пайп отдаёт как есть.
func dimLine(line string, tty bool) string {
	if !tty {
		return line
	}
	return ansiDim + line + ansiReset
}

// Write принимает кусок ответа и печатает все завершённые строки.
func (r *renderer) Write(text string) {
	for {
		index := strings.IndexByte(text, '\n')
		if index < 0 {
			r.buf.WriteString(text)
			return
		}
		r.buf.WriteString(text[:index])
		r.line(r.buf.String())
		r.buf.Reset()
		text = text[index+1:]
	}
}

// Flush печатает хвост без перевода строки и незакрытую таблицу.
func (r *renderer) Flush() {
	if r.buf.Len() > 0 {
		r.line(r.buf.String())
		r.buf.Reset()
	}
	r.flushTable()
}

// line печатает строку, копит таблицу и приглушает текст внутри блока кода.
func (r *renderer) line(line string) {
	line = sanitize(line)
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "|") {
		r.flushTable()
	}
	if strings.HasPrefix(trimmed, "```") {
		r.inFence = !r.inFence
		return
	}
	if r.inFence {
		os.Stdout.WriteString(ansiDim + line + ansiReset + "\n")
		return
	}
	if strings.HasPrefix(trimmed, "|") {
		r.table = append(r.table, trimmed)
		return
	}
	r.writeText(line)
}

// writeText печатает строку текста, перенося её по словам под ширину окна
// с висячим отступом для списков и цитат.
func (r *renderer) writeText(line string) {
	width := terminalWidth() - 1
	if width <= 0 {
		width = 79
	} else if width < 8 {
		width = 8
	}
	if rendered := renderLine(line); visibleWidth(rendered) <= width {
		os.Stdout.WriteString(rendered + "\n")
		return
	}

	trimmed := strings.TrimSpace(line)
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	prefix, content := indent, trimmed
	switch {
	case strings.HasPrefix(trimmed, "- "), strings.HasPrefix(trimmed, "* "):
		prefix += "• "
		content = strings.TrimSpace(trimmed[2:])
	case strings.HasPrefix(trimmed, "> "):
		prefix += ansiDim + "│ " + ansiReset
		content = strings.TrimSpace(trimmed[2:])
	case strings.HasPrefix(trimmed, "#"):
		content = strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
	}

	parts := wrapText(plainInline(content), width-visibleWidth(prefix))
	hang := strings.Repeat(" ", visibleWidth(prefix))
	for i, part := range parts {
		start := hang
		if i == 0 {
			start = prefix
		}
		os.Stdout.WriteString(start + inline(part) + "\n")
	}
}

// flushTable печатает таблицу: колонки под ширину окна, ячейки переносятся.
func (r *renderer) flushTable() {
	if len(r.table) == 0 {
		return
	}
	lines := r.table
	rows := parseTable(lines)
	r.table = nil
	if len(rows) == 0 {
		// Огрызок таблицы (одна строка-разделитель) не должен исчезать
		// из ответа: печатаем его как обычный текст.
		for _, line := range lines {
			r.writeText(line)
		}
		return
	}
	widths := fitWidths(columnWidths(rows), terminalWidth()-1)
	align := tableAlign(lines)
	for i, cells := range rows {
		for _, line := range wrapRowAligned(cells, widths, align) {
			if i == 0 {
				line = ansiBold + line + ansiReset
			}
			os.Stdout.WriteString(line + "\n")
		}
		if i < len(rows)-1 {
			os.Stdout.WriteString(tableRule(widths) + "\n")
		}
	}
}

// wrapRow раскладывает строку таблицы на физические строки: ячейка шире
// колонки переносится по словам, остальные добиваются пробелами.
func wrapRow(cells []string, widths []int) []string {
	return wrapRowAligned(cells, widths, nil)
}

// tableAlign читает строку-разделитель: :--- слева, :---: по центру, ---: справа.
func tableAlign(lines []string) []byte {
	for _, line := range lines {
		cells := splitRow(line)
		if len(cells) == 0 || !isSeparatorRow(cells) {
			continue
		}
		align := make([]byte, len(cells))
		for i, cell := range cells {
			left := strings.HasPrefix(cell, ":")
			right := strings.HasSuffix(cell, ":")
			switch {
			case left && right:
				align[i] = 'c'
			case right:
				align[i] = 'r'
			default:
				align[i] = 'l'
			}
		}
		return align
	}
	return nil
}

// wrapRowAligned раскладывает ячейки строки на физические строки: ячейка шире
// колонки переносится по словам, остальные добиваются пробелами по
// выравниванию колонки. wrapRow — вариант без выравнивания.
func wrapRowAligned(cells []string, widths []int, align []byte) []string {
	wrapped := make([][]string, len(cells))
	height := 1
	for i, cell := range cells {
		width := 0
		if i < len(widths) {
			width = widths[i]
		}
		if visibleWidth(inline(cell)) <= width {
			wrapped[i] = []string{inline(cell)}
			continue
		}
		wrapped[i] = wrapText(plainInline(cell), width)
		if len(wrapped[i]) > height {
			height = len(wrapped[i])
		}
	}

	lines := make([]string, 0, height)
	for h := 0; h < height; h++ {
		parts := make([]string, len(cells))
		for i := range cells {
			text := ""
			if h < len(wrapped[i]) {
				text = wrapped[i][h]
			}
			width := 0
			if i < len(widths) {
				width = widths[i]
			}
			if visibleWidth(text) == 0 {
				// Пустая ячейка: только пробелы, без escape-кода, иначе
				// хвост строки не обрежется и останется висеть пробел.
				text = ""
			}
			pad := width - visibleWidth(text)
			if pad < 0 {
				pad = 0
			}
			parts[i] = padCell(text, pad, align, i)
		}
		lines = append(lines, strings.TrimRight(strings.Join(parts, " "+gridBar()+" "), " "))
	}
	return lines
}

// padCell добивает ячейку до ширины колонки по её выравниванию.
func padCell(text string, pad int, align []byte, i int) string {
	if text == "" {
		return strings.Repeat(" ", pad)
	}
	spaces := strings.Repeat(" ", pad)
	if i < len(align) {
		switch align[i] {
		case 'r':
			return spaces + text
		case 'c':
			left := pad / 2
			return strings.Repeat(" ", left) + text + strings.Repeat(" ", pad-left)
		}
	}
	return text + spaces
}

// wrapText переносит текст по словам, длинные слова режет принудительно.
func wrapText(text string, width int) []string {
	if width <= 0 {
		return []string{text}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	line := ""
	for _, word := range words {
		for displayWidth(word) > width {
			if line != "" {
				lines = append(lines, line)
				line = ""
			}
			head, rest := splitAtWidth(word, width)
			lines = append(lines, head)
			word = rest
		}
		switch {
		case line == "":
			line = word
		case displayWidth(line)+1+displayWidth(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// plainInline убирает инлайн-разметку, чтобы переносить чистый текст.
func plainInline(text string) string {
	text = autoLink.ReplaceAllString(text, "$1")
	return strings.NewReplacer("**", "", "*", "", "`", "").Replace(brTag.ReplaceAllString(text, " "))
}

// visibleWidth — длина строки без escape-последовательностей.
func visibleWidth(text string) int {
	return displayWidth(stripAnsi(text))
}

// parseTable превращает строки таблицы в ячейки, выбрасывая разделитель
// вида |---|---|.
func parseTable(lines []string) [][]string {
	var rows [][]string
	for _, line := range lines {
		cells := splitRow(line)
		if isSeparatorRow(cells) {
			continue
		}
		// Как GitHub: ячейки сверх шапки не показываем, иначе у сетки
		// появляются колонки, которых в заголовке нет.
		if len(rows) > 0 && len(cells) > len(rows[0]) {
			cells = cells[:len(rows[0])]
		}
		rows = append(rows, cells)
	}
	return rows
}

// splitRow режет строку по неэкранированным | и убирает пустые края.
// Экранированный \| остаётся в ячейке обычным символом: иначе строка
// с примером синтаксиса таблицы разваливает сетку на лишние колонки.
func splitRow(line string) []string {
	var parts []string
	var cell strings.Builder
	runes := []rune(strings.TrimSpace(line))
	for i := 0; i < len(runes); i++ {
		if runes[i] == '\\' && i+1 < len(runes) && runes[i+1] == '|' {
			cell.WriteRune('|')
			i++
			continue
		}
		if runes[i] == '|' {
			parts = append(parts, cell.String())
			cell.Reset()
			continue
		}
		cell.WriteRune(runes[i])
	}
	parts = append(parts, cell.String())
	if len(parts) > 0 && parts[0] == "" {
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// isSeparatorRow — строка из дефисов и двоеточий, задающая выравнивание.
func isSeparatorRow(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if cell == "" || strings.Trim(cell, ":-") != "" {
			return false
		}
	}
	return true
}

// columnWidths считает ширину колонок по видимому тексту, без escape-кодов.
func columnWidths(rows [][]string) []int {
	var widths []int
	for _, cells := range rows {
		for i, cell := range cells {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			if width := visibleWidth(inline(cell)); width > widths[i] {
				widths[i] = width
			}
		}
	}
	return widths
}

// fitWidths сжимает самые широкие колонки, пока это возможно: колонка уже
// четырёх клеток не сжимается, поэтому очень узкое окно таблица может
// перерасти.
// Разделитель между колонками занимает три знакоместа.
func fitWidths(widths []int, limit int) []int {
	if limit < 10 {
		limit = 10
	}
	total := 3 * (len(widths) - 1)
	for _, width := range widths {
		total += width
	}
	for total > limit {
		widest := -1
		for i, width := range widths {
			if width > 4 && (widest < 0 || width > widths[widest]) {
				widest = i
			}
		}
		if widest < 0 {
			break
		}
		widths[widest]--
		total--
	}
	return widths
}

// stripAnsi убирает escape-последовательности, оставляя видимый текст.
// Разбирается вся CSI/OSC-последовательность, а не «до первой m»: иначе
// \x1b[K или \x1b[2J в строке съедали бы её целиком.
func stripAnsi(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		if text[i] != 0x1b {
			b.WriteByte(text[i])
			i++
			continue
		}
		i++
		if i >= len(text) {
			break
		}
		switch text[i] {
		case '[': // CSI: параметры и финальный байт 0x40–0x7e
			i++
			for i < len(text) && !(text[i] >= 0x40 && text[i] <= 0x7e) {
				i++
			}
			if i < len(text) {
				i++
			}
		case ']': // OSC: до BEL или ST (ESC \)
			i++
			for i < len(text) && text[i] != 0x07 && !(text[i] == 0x1b && i+1 < len(text) && text[i+1] == '\\') {
				i++
			}
			if i < len(text) {
				if text[i] == 0x07 {
					i++
				} else if i+1 < len(text) {
					i += 2
				}
			}
		default:
			i++
		}
	}
	return b.String()
}

// renderLine размечает строку: заголовок, список, жирный, курсив, код.
func renderLine(line string) string {
	line = brTag.ReplaceAllString(line, " ")
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]

	switch {
	case hrLine.MatchString(trimmed):
		return ansiDim + strings.Repeat("─", 32) + ansiReset
	case strings.HasPrefix(trimmed, ">"):
		text := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
		return indent + ansiDim + "│ " + ansiReset + inline(text)
	case strings.HasPrefix(trimmed, "- [ ] "):
		return indent + "☐ " + inline(trimmed[len("- [ ] "):])
	case strings.HasPrefix(trimmed, "- [x] "), strings.HasPrefix(trimmed, "- [X] "):
		return indent + "☑ " + inline(trimmed[len("- [x] "):])
	case strings.HasPrefix(trimmed, "#"):
		text := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		// inline() уже закрывает разметку сбросом: второй не нужен.
		return indent + ansiBold + strings.TrimSuffix(headingText(text), ansiReset) + ansiReset
	case strings.HasPrefix(trimmed, "- "), strings.HasPrefix(trimmed, "* "):
		return indent + "• " + inline(trimmed[2:])
	}
	return indent + inline(trimmed)
}

// headingText — заголовок: разметка внутри работает, а регистр поднимается
// только у обычного текста: код и адреса ссылок остаются как написаны.
func headingText(text string) string {
	var b strings.Builder
	rest := text
	for len(rest) > 0 {
		start, run := codeSpanStart(rest)
		if run == 0 {
			b.WriteString(upperOutsideLinks(rest))
			break
		}
		b.WriteString(upperOutsideLinks(rest[:start]))
		closing := strings.Repeat("`", run)
		end := strings.Index(rest[start+run:], closing)
		if end < 0 {
			b.WriteString(rest[start:])
			break
		}
		after := start + run + end + run
		b.WriteString(rest[start:after])
		rest = rest[after:]
	}
	return inline(b.String())
}

// upperOutsideLinks поднимает регистр текста, не трогая адреса ссылок.
func upperOutsideLinks(text string) string {
	matches := linkTag.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return strings.ToUpper(text)
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(strings.ToUpper(text[last:m[0]]))
		b.WriteString("[" + strings.ToUpper(text[m[2]:m[3]]) + "](" + text[m[4]:m[5]] + ")")
		last = m[1]
	}
	b.WriteString(strings.ToUpper(text[last:]))
	return b.String()
}

// inline расставляет жирный, курсив и код внутри строки.
func inline(text string) string {
	var b strings.Builder
	bold, italic := false, false
	for len(text) > 0 {
		start, run := codeSpanStart(text)
		if run == 0 {
			b.WriteString(emphasis(text, &bold, &italic))
			break
		}
		b.WriteString(emphasis(text[:start], &bold, &italic))
		rest := text[start+run:]
		closing := strings.Index(rest, strings.Repeat("`", run))
		if closing < 0 {
			b.WriteString(emphasis(text[start:], &bold, &italic))
			break
		}
		// Код внутри кавычек печатается буквально: звёздочки и теги в нём
		// не разметка, а символы, которые просили показать.
		b.WriteString(ansiCode + codeText(rest[:closing]) + ansiReset)
		if bold {
			b.WriteString(ansiBold)
		}
		if italic {
			b.WriteString(ansiItalic)
		}
		text = rest[closing+run:]
	}
	b.WriteString(ansiReset)
	return b.String()
}

// codeSpanStart находит первый прогон обратных кавычек: позицию и длину.
func codeSpanStart(text string) (start, run int) {
	i := strings.IndexByte(text, '`')
	if i < 0 {
		return 0, 0
	}
	for i+run < len(text) && text[i+run] == '`' {
		run++
	}
	return i, run
}

// codeText убирает по одному пробелу с краёв, как это делает Markdown:
// “ `код` “ показывает `код`, а не пробелы вокруг.
func codeText(body string) string {
	if strings.HasPrefix(body, " ") && strings.HasSuffix(body, " ") && strings.TrimSpace(body) != "" {
		return body[1 : len(body)-1]
	}
	return body
}

// emphasis рисует жирный и курсив обычного текста, попутно убирая ссылки,
// HTML-теги и зачёркивание.
func emphasis(text string, bold, italic *bool) string {
	text = brTag.ReplaceAllString(text, " ")
	text = cleanMarkup(text)
	var b strings.Builder
	for i := 0; i < len(text); {
		switch {
		// Закрывающий маркер toggle-ит даже без пары впереди: иначе от
		// «**Хронология**» оставалась висеть звёздочка.
		case strings.HasPrefix(text[i:], "**") && (*bold || strings.Contains(text[i+2:], "**")):
			b.WriteString(toggle(bold, ansiBold))
			i += 2
		case text[i] == '*' && (*italic || strings.Contains(text[i+1:], "*")):
			b.WriteString(toggle(italic, ansiItalic))
			i++
		case strings.HasPrefix(text[i:], "**"):
			b.WriteString("**")
			i += 2
		default:
			b.WriteByte(text[i])
			i++
		}
	}
	return b.String()
}

// cleanMarkup убирает ссылки, HTML-теги и зачёркивание, оставляя текст.
func cleanMarkup(text string) string {
	text = imageTag.ReplaceAllString(text, "")
	text = linkTag.ReplaceAllStringFunc(text, func(match string) string {
		parts := linkTag.FindStringSubmatch(match)
		if parts[1] == "" {
			return parts[2]
		}
		return parts[1]
	})
	text = autoLink.ReplaceAllString(text, "$1")
	text = blockTag.ReplaceAllString(text, " ")
	text = htmlTag.ReplaceAllString(text, "")
	text = strikeTag.ReplaceAllString(text, "$1")
	return strings.NewReplacer(
		"&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&#39;", "'", "&nbsp;", " ",
	).Replace(text)
}

// toggle переключает признак и возвращает escape-последовательность.
func toggle(on *bool, style string) string {
	*on = !*on
	if *on {
		return style
	}
	return ansiReset
}

// gridColor — серый 80-80-80 из 256-цветной палитры (239 = 78,78,78).
func gridColor() string {
	return "\x1b[38;5;239m"
}

// gridBar — вертикальный разделитель колонок.
func gridBar() string {
	return gridColor() + "│\x1b[39m"
}

// tableRule — горизонтальный разделитель строк с перекрёстками.
func tableRule(widths []int) string {
	parts := make([]string, len(widths))
	for i, width := range widths {
		parts[i] = strings.Repeat("─", width)
	}
	return gridColor() + strings.Join(parts, "─┼─") + "\x1b[39m"
}

// sanitize убирает управляющие последовательности из текста модели:
// escape-коды терминала, OSC и прочие C0-символы кроме табуляции.
func sanitize(text string) string {
	text = specialToken.ReplaceAllString(text, "")
	var b strings.Builder
	for i := 0; i < len(text); {
		switch text[i] {
		case 0x1b:
			i++
			if i >= len(text) {
				break
			}
			switch text[i] {
			case '[': // CSI: пропускаем «[», затем параметры и финальный байт
				i++
				for i < len(text) && !(text[i] >= 0x40 && text[i] <= 0x7e) {
					i++
				}
				if i < len(text) {
					i++
				}
			case ']': // OSC: до BEL или ST (ESC \)
				for i < len(text) && text[i] != 0x07 && !(text[i] == 0x1b && i+1 < len(text) && text[i+1] == '\\') {
					i++
				}
				if i < len(text) {
					if text[i] == 0x07 {
						i++
					} else if i+1 < len(text) {
						i += 2
					}
				}
			default:
				i++
			}
		case 0x07, 0x08, 0x0b, 0x0c, 0x0d:
			i++
		default:
			// C0 кроме табуляции, DEL и C1 (0x80–0x9f как руны): часть
			// терминалов исполняет их как управляющие последовательности.
			r, size := utf8.DecodeRuneInString(text[i:])
			if (r < 0x20 && r != '\t') || (r >= 0x7f && r <= 0x9f) {
				i += size
				continue
			}
			b.WriteString(text[i : i+size])
			i += size
		}
	}
	return b.String()
}

// runeWidth — ширина знака в клетках терминала: CJK и эмодзи занимают две.
func runeWidth(r rune) int {
	switch {
	case r < 0x1100:
		return 1
	case r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f,
		r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

// zeroWidth — знак не занимает клетку: диакритика, селекторы вариантов,
// модификаторы тона кожи и невидимые разделители.
func zeroWidth(r rune) bool {
	switch {
	case r == 0x200b, r == 0x200c, r == 0x200d, r == 0x2060, r == 0xfeff:
		return true
	case r >= 0xfe00 && r <= 0xfe0f, r >= 0xe0100 && r <= 0xe01ef:
		return true
	case r >= 0x1f3fb && r <= 0x1f3ff:
		return true
	}
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r)
}

// cellWidth — сколько клеток занимает один знак вне составных эмодзи.
func cellWidth(r rune) int {
	if zeroWidth(r) {
		return 0
	}
	return runeWidth(r)
}

// displayWidth — ширина строки в клетках терминала. Составные эмодзи (ZWJ,
// модификаторы, пары региональных индикаторов) считаются одним знаком:
// иначе курсор уезжает внутрь семьи эмодзи, а таблицы разъезжаются.
func displayWidth(text string) int {
	width := 0
	joined, flag := false, false
	for _, r := range text {
		if joined {
			joined = false
			continue
		}
		if zeroWidth(r) {
			joined = r == 0x200d
			continue
		}
		if r >= 0x1f1e6 && r <= 0x1f1ff {
			if flag {
				flag = false
				continue
			}
			flag = true
			width += 2
			continue
		}
		flag = false
		width += runeWidth(r)
	}
	return width
}

// splitAtWidth режет строку по ширине в клетках.
// Знак шире лимита отдаётся отдельной строкой: иначе на width==1 и широком
// символе возвращался бы тот же текст и wrapText крутился бы вечно.
func splitAtWidth(text string, limit int) (string, string) {
	var b strings.Builder
	used := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		width := cellWidth(r)
		if used+width > limit {
			if used == 0 {
				return text[i : i+size], text[i+size:]
			}
			return b.String(), text[i:]
		}
		used += width
		b.WriteString(text[i : i+size])
		i += size
	}
	return b.String(), ""
}
