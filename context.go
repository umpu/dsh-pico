package main

// context.go — the two runtime facts DeepSeek Harness puts in front of the
// model: the working directory as a system section, and the date as a user
// reminder in the chat application's format. Neither carries instructions, so
// no system prompt of our own is involved.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// systemEnvironment — строка окружения в том виде, в каком её пишет DSH:
// Current working directory: "/path". Там, где объявлены серверные веб-тулы,
// к ней добавляется одна фраза о них: модель этими инструментами пользуется,
// но перечислить их среди своих не может — в списке они не выглядят функциями,
// — и уверенно отвечает, что поиска у неё нет.
func systemEnvironment(serverWeb bool) string {
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		cwd = "."
	}
	line := "Current working directory: " + strconv.Quote(cwd) + "."
	if serverWeb {
		line += " Server-side tools deepseek_web_search and deepseek_read_url are available in this request."
	}
	return line
}

// weekdays — названия дней недели в порядке от понедельника, как в приложении
// DeepSeek: Intl.DateTimeFormat('en-US', { weekday: 'long' }) для остальных.
var weekdays = map[string][7]string{
	"zh": {"星期一", "星期二", "星期三", "星期四", "星期五", "星期六", "星期日"},
	"en": {"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"},
	"ja": {"月曜日", "火曜日", "水曜日", "木曜日", "金曜日", "土曜日", "日曜日"},
	"es": {"Lunes", "Martes", "Miércoles", "Jueves", "Viernes", "Sábado", "Domingo"},
	"fr": {"Lundi", "Mardi", "Mercredi", "Jeudi", "Vendredi", "Samedi", "Dimanche"},
	"de": {"Montag", "Dienstag", "Mittwoch", "Donnerstag", "Freitag", "Samstag", "Sonntag"},
	"ru": {"Понедельник", "Вторник", "Среда", "Четверг", "Пятница", "Суббота", "Воскресенье"},
	"pt": {"Segunda-feira", "Terça-feira", "Quarta-feira", "Quinta-feira", "Sexta-feira", "Sábado", "Domingo"},
}

// languageNames — как язык называет сам себя в последнем сегменте напоминания.
var languageNames = map[string]string{
	"zh": "中文", "en": "English", "ja": "日本語", "es": "español",
	"fr": "français", "de": "Deutsch", "ru": "русский", "pt": "português",
}

// reminderLanguage выбирает язык напоминания по локали хоста: сначала LC_ALL,
// затем LC_MESSAGES и LANG; без известного языка — английский, как в DSH.
func reminderLanguage() string {
	locale := ""
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := os.Getenv(name); value != "" {
			locale = value
			break
		}
	}
	locale = strings.ToLower(locale)
	if i := strings.IndexAny(locale, "._@-"); i > 0 {
		locale = locale[:i]
	}
	if _, ok := weekdays[locale]; ok {
		return locale
	}
	return "en"
}

// reminderText — строка "date,weekday,location,platform,language": локация
// пуста (у хоста нет геопозиции), платформа — Web: из двух значений, которые
// знает API (App и Web), это единственное, что подходит немобильному клиенту.
func reminderText(now time.Time) string {
	language := reminderLanguage()
	day := (int(now.Weekday()) + 6) % 7 // понедельник — первый
	return fmt.Sprintf("%s,%s,,Web,%s", now.Format("2006-01-02"), weekdays[language][day], languageNames[language])
}

// reminderMessage — сообщение с датой в документированном виде: роль
// latest_reminder и голая строка без обёрток. API принимает его только
// непосредственно перед сообщением пользователя, поэтому порядок задаёт runTurn.
func reminderMessage() Message {
	return Message{Role: "latest_reminder", Content: reminderText(time.Now())}
}
