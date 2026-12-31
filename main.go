// main.go — точка входа Telegram-бота (Go-порт main.py, python-telegram-bot v20+).
//
// Запуск:
//
//	go build -o dtek.exe .
//	dtek.exe
//
// Переменные окружения (или .env):
//
//	TELEGRAM_BOT_TOKEN (обязательно)
//	DTEK_STREET        (обязательно; улица в написании, как на сайте ДТЭК)
//	DTEK_HOUSE         (обязательно; номер дома)
//	POLL_INTERVAL      (секунды, по умолчанию 60)
//	STATE_FILE         (путь к файлу состояния, по умолчанию state.json рядом с бинарником)
//
// Статус электричества с Tuya-розетки (MQTT, блок «Сейчас»; пусто = выключено):
//
//	MQTT_BROKER        адрес брокера, напр. 127.0.0.1:1883 (локально, plain, без TLS)
//	MQTT_USER          логин
//	MQTT_PASS          пароль
//	MQTT_TOPIC         топик (по умолчанию rgb/rgb-ic-go)
//	MQTT_STALE_AFTER   секунд тишины агента до «роутер недоступен» (по умолчанию 150)
//	MQTT_CONFIRM_AFTER секунд непрерывного online:false до статуса «нет питания» (по умолчанию 50)
//
// Логика сообщений:
//   - изменилось РЕАЛЬНОЕ расписание группы дома (schedule_fingerprint)
//     ИЛИ sub_type появился/сменился/сдвинул время И оно выходит за 🔴-интервалы (или времени нет)
//     (при решении громко/тихо учитывается только БУДУЩАЯ часть: всё, что до текущего
//     момента, игнорируется — правки целиком в прошлом дают тихое обновление)
//     -> новое сообщение СО ЗВУКОМ, старое удаляется
//     (исчезновение sub_type громкого уведомления не даёт — только тихое редактирование,
//     при этом его запись убирается из блока «Последнее обновление»);
//   - изменился только fingerprint (текст карточки) -> тихое редактирование
//     (так же обновляется блок «Сейчас» — статус розетки, громких уведомлений он не даёт);
//   - сообщению >= 47.5 ч и данных нет -> сообщение удаляется («сгорает»),
//     подписка остаётся (message_id = None);
//   - при следующем изменении fact.update чат получает новое громкое сообщение.
//
// Команды: /start — включить отслеживание, /stop — полностью отписаться.
//
// Тег ajax: при сборке с -tags ajax этот файл (и dtek_parser.go) не участвует —
// собирается самостоятельный тестовый скрипт ajax.go (его func main).
//go:build !ajax

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // встроенная база часовых зон: Europe/Kyiv работает и без tzdata в ОС

	tb "gopkg.in/tucnak/telebot.v2"

	"dtek/pkg/mqttclient"
)

const (
	maxMessageLen = 4096 // лимит Telegram — в символах (считаем в UTF-16 единицах)

	// минимальный интервал опроса ДТЭК, чтобы не получить бан за частые запросы
	minPollIntervalSec = 10

	// Telegram не даёт удалять сообщения старше 48 ч — «сжигаем» карточку чуть раньше
	expireAfter = 47.5 * 3600

	// callback_data кнопки переключения режима звука
	muteToggle = "mute_toggle"
)

// Режим звука «громких» уведомлений (по одному на чата).
const (
	soundOn    = "on"    // 🔊 Звук: Включен — со звуком
	soundOff   = "off"   // 🔇 Звук: Выключен — без звука
	soundNight = "night" // 🌙 Звук: Ночной (8-22) — звук днём, тишина с 22:00 до 8:00
)

// nightStartHour / nightEndHour — границы «тихих» часов ночного режима (локальное время).
const (
	nightStartHour = 22
	nightEndHour   = 8
)

// soundCycle — порядок переключения режимов по кнопке.
var soundCycle = []string{soundOn, soundOff, soundNight}

// nextSoundMode — следующий режим в цикле.
func nextSoundMode(mode string) string {
	for i, m := range soundCycle {
		if m == mode {
			return soundCycle[(i+1)%len(soundCycle)]
		}
	}
	return soundOn
}

// inNightWindow — true, если текущее время в пределах ночных часов [start, end).
func inNightWindow(now time.Time) bool {
	h := now.In(kyivTZ).Hour()
	return h >= nightStartHour || h < nightEndHour
}

// soundActive — нужно ли сейчас звук для данного режима.
// Вызывается в момент отправки «громкого» уведомления.
func soundActive(mode string, now time.Time) bool {
	switch mode {
	case soundOff:
		return false
	case soundNight:
		return !inNightWindow(now)
	default: // soundOn и неизвестные значения (старые записи)
		return true
	}
}

var logger = log.New(os.Stderr, "", log.LstdFlags)

// POWER — MQTT-подписчик статуса розетки; nil, если MQTT не настроен
// (блок «Сейчас» тогда не показывается).
var POWER *mqttclient.Client

// powerSnapshot — текущий статус розетки (при выключенном MQTT — нулевой Snapshot).
// Берёт только собственный мьютекс пакета: порядок блокировок STATE.mu -> power.
func powerSnapshot() mqttclient.Snapshot {
	return POWER.Snapshot() // nil-безопасно
}

// stateFile — путь к файлу состояния (env STATE_FILE или state.json рядом с бинарником).
// Определяется после загрузки .env, поэтому это функция, а не константа.
func stateFile() string {
	return envOr("STATE_FILE", defaultStateFile())
}

func defaultStateFile() string {
	// Как и с .env: сначала рабочая директория (go run ., запуск из каталога
	// проекта), затем — рядом с бинарником (dtek.exe из каталога проекта).
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, "state.json")
	}
	exe, err := os.Executable()
	if err != nil {
		return "state.json"
	}
	return filepath.Join(filepath.Dir(exe), "state.json")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// --------------------------------------------------------------------------- //
// Глобальное состояние (in-memory + state.json)
// --------------------------------------------------------------------------- //

// Tracked — карточка подписки. MessageID == nil — карточка «сгорела»,
// подписка активна (новое громкое сообщение придёт при следующем fact.update).
type Tracked struct {
	MessageID *int
	CreatedAt float64 // unix time отправки сообщения
	SoundMode string  // режим звука: soundOn | soundOff | soundNight
}

// state — последнее успешное расписание + отпечатки + подписки.
// Доступ только под s.mu (poll-цикл и хендлеры телеграм-обновлений идут параллельно).
type state struct {
	mu             sync.Mutex
	Report         *OutageReport // последний УСПЕШНЫЙ результат (хранится и в state.json: last_report)
	LastError      *string
	LastScheduleFp *string         // канонический отпечаток расписания (state.json)
	LastSubType    *string         // сохраняется в state.json
	LastSubStart   *string         // start_date верхнего блока (state.json)
	LastSubEnd     *string         // end_date верхнего блока (state.json)
	SubWindowKnown bool            // False: в state.json ещё нет last_sub_start/end
	LastDiff       *map[string]any // снимок «Было/Стало» последнего громкого изменения (state.json)
	LastFactUpdate *string         // последнее фактическое время обновления (state.json)
	Chats          map[int64]*Tracked
	RetryLoud      map[int64]bool // чаты, где громкая отправка не удалась
	EmptyStreak    int            // подряд идущих «пустых» ответов ДТЭК
	RenderedFp     *string        // fingerprint текста, уже показанного в чатах
	PowerState     string         // подтверждённый статус розетки (state.json: power.state)
	PowerSince     int64          // unix-время начала этого статуса (state.json: power.since)
}

var STATE = &state{
	Chats:     map[int64]*Tracked{},
	RetryLoud: map[int64]bool{},
}

// --------------------------------------------------------------------------- //
// Персистентность
// --------------------------------------------------------------------------- //

// loadState читает chats, last_schedule_fp и параметры sub_type из state.json.
// Повреждённый файл не роняет бота. Вызывается один раз при старте, до запуска бота.
func loadState(path string) {
	if _, err := os.Stat(path); err != nil {
		logger.Printf("Файл состояния %s не найден — старт с пустого состояния", path)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		broken := path + ".corrupt"
		logger.Printf("Не удалось прочитать %s (%s); перенесён в %s", path, err, broken)
		os.Rename(path, broken)
		return
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		broken := path + ".corrupt"
		logger.Printf("Не удалось разобрать %s (%s); перенесён в %s", path, err, broken)
		os.Rename(path, broken)
		return
	}

	chats := map[int64]*Tracked{}
	if chatsRaw, ok := raw["chats"].(map[string]any); ok {
		for chatIDStr, itemRaw := range chatsRaw {
			chatID, err := strconv.ParseInt(chatIDStr, 10, 64)
			if err != nil {
				continue
			}
			item, _ := itemRaw.(map[string]any)
			// поле "screen" из старых state.json игнорируется
			var mid *int
			if m, ok := item["message_id"].(float64); ok {
				v := int(m)
				mid = &v
			}
			// нет created_at (старый формат) — считаем сообщение свежим
			created := float64(time.Now().Unix())
			if c, ok := item["created_at"].(float64); ok && c != 0 {
				created = c
			}
			// режим звука: новое поле sound_mode; миграция со старого bool muted
			mode, _ := item["sound_mode"].(string)
			if mode == "" {
				if muted, ok := item["muted"].(bool); ok && muted {
					mode = soundOff
				} else {
					mode = soundOn
				}
			}
			chats[chatID] = &Tracked{MessageID: mid, CreatedAt: created, SoundMode: mode}
		}
	}

	var lastScheduleFp *string
	if lsf, present := raw["last_schedule_fp"]; present && lsf != nil {
		if s, ok := lsf.(string); ok {
			// миграция: старые версии писали первой строкой служебную метку "v2"
			lines := strings.Split(s, "\n")
			if len(lines) > 0 && lines[0] == "v2" {
				s = strings.Join(lines[1:], "\n")
			}
			// пустая строка — это ИЗВЕСТНОЕ состояние «данные были, графика нет»
			// (например, пришёл только sub_type), а не «данных не было» (null/нет поля).
			// Иначе после рестарта появление графика считалось бы базовой линией
			// и приходило без звука.
			v := s
			lastScheduleFp = &v
		}
	}
	lastSubType := strOrNil(raw["last_sub_type"])
	lastSubStart := strOrNil(raw["last_sub_start"])
	lastSubEnd := strOrNil(raw["last_sub_end"])
	// файлы старого формата не содержат время блока — тогда оно станет «базовой линией»
	_, hasStart := raw["last_sub_start"]
	_, hasEnd := raw["last_sub_end"]
	subWindowKnown := hasStart && hasEnd
	// нет поля (старый формат) или структура битая -> блока «Было/Стало» просто нет
	lastDiff := ParseDiff(raw["last_diff"])
	// diff с прошлых суток (или уже целиком в прошлом) не адаптируется, а удаляется
	if lastDiff != nil && !DiffIsActive(*lastDiff, time.Now()) {
		lastDiff = nil
	}
	lastFactUpdate := strOrNil(raw["last_fact_update"])
	// последний успешный отчёт: после рестарта карточки строятся из него, пока ДТЭК
	// отдаёт пустые данные (иначе — «Данные ещё загружаются» до первого нормального ответа)
	var lastReport *OutageReport
	if rr, ok := raw["last_report"]; ok && rr != nil {
		if blob, err := json.Marshal(rr); err == nil {
			var rep OutageReport
			if err := json.Unmarshal(blob, &rep); err == nil && rep.TodayDate != nil && !rep.IsEmpty() {
				lastReport = &rep
			} else if err != nil {
				logger.Printf("last_report в %s не разобран (%s) — игнорируем", path, err)
			}
		}
	}

	// статус розетки: только состояние и момент его начала (retained времени не несёт)
	powerState, powerSince := "", int64(0)
	if pw, ok := raw["power"].(map[string]any); ok {
		powerState, _ = pw["state"].(string)
		if v, ok := pw["since"].(float64); ok {
			powerSince = int64(v)
		}
	}

	STATE.mu.Lock()
	STATE.PowerState = powerState
	STATE.PowerSince = powerSince
	STATE.Chats = chats
	STATE.LastScheduleFp = lastScheduleFp
	STATE.LastSubType = lastSubType
	STATE.LastSubStart = lastSubStart
	STATE.LastSubEnd = lastSubEnd
	STATE.SubWindowKnown = subWindowKnown
	STATE.LastDiff = lastDiff
	STATE.LastFactUpdate = lastFactUpdate
	STATE.Report = lastReport
	STATE.mu.Unlock()

	logger.Printf("Загружено чатов: %d, last_schedule_fp=%s, last_sub_type=%s",
		len(chats), deref(lastScheduleFp), deref(lastSubType))
}

// saveState — атомарная запись: временный файл -> flush + fsync -> os.Rename.
// При сбое питания остаётся либо старая, либо новая полная версия файла.
// Вызывается с STATE.mu уже захваченным.
func saveState() bool {
	path := stateFile()
	data := map[string]any{
		"last_schedule_fp": STATE.LastScheduleFp,
		"last_sub_type":    STATE.LastSubType,
		"last_sub_start":   STATE.LastSubStart,
		"last_sub_end":     STATE.LastSubEnd,
		"last_diff":        STATE.LastDiff, // map или null
		"last_fact_update": STATE.LastFactUpdate,
		"last_report":      STATE.Report, // последний успешный отчёт или null
		"chats":            make(map[string]any, len(STATE.Chats)),
	}
	if STATE.PowerState != "" {
		data["power"] = map[string]any{"state": STATE.PowerState, "since": STATE.PowerSince}
	}
	for chatID, t := range STATE.Chats {
		data["chats"].(map[string]any)[strconv.FormatInt(chatID, 10)] = map[string]any{
			"message_id": t.MessageID, // int или null
			"created_at": t.CreatedAt,
			"sound_mode": t.SoundMode,
		}
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		logger.Printf("Не удалось создать %s: %s", tmp, err)
		return false
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		logger.Printf("Не удалось сериализовать состояние: %s", err)
		f.Close()
		os.Remove(tmp)
		return false
	}
	if err := f.Sync(); err != nil {
		logger.Printf("Не удалось fsync %s: %s", tmp, err)
	}
	if err := f.Close(); err != nil {
		logger.Printf("Не удалось закрыть %s: %s", tmp, err)
		os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, path); err != nil { // атомарно и на POSIX, и на Windows
		logger.Printf("Не удалось сохранить состояние в %s: %s", path, err)
		os.Remove(tmp)
		return false
	}
	// best-effort: зафиксировать переименование на диске (POSIX)
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		dir.Sync()
		dir.Close()
	}
	return true
}

// --------------------------------------------------------------------------- //
// Рендер экранов
// --------------------------------------------------------------------------- //

// soundButton — кнопка переключения режима звука: подписывает текущий режим
// (🔊 Включен / 🔇 Выключен / 🌙 Ночной (22-8)).
func soundButton(mode string) tb.InlineButton {
	switch mode {
	case soundOff:
		return tb.InlineButton{Text: "🔇 Звук: Выключен", Data: muteToggle}
	case soundNight:
		return tb.InlineButton{Text: "🌙 Звук: Ночной (8-22)", Data: muteToggle}
	default: // soundOn
		return tb.InlineButton{Text: "🔊 Звук: Включен", Data: muteToggle}
	}
}

// render — текст карточки + inline-клавиатура. Вызывается с STATE.mu захваченным.
// mode — текущий режим звука этого чата (для подписи кнопки).
func render(mode string) (string, *tb.ReplyMarkup) {
	if STATE.Report == nil {
		return "Данные ещё загружаются, попробуйте через минуту.", &tb.ReplyMarkup{}
	}
	text := STATE.Report.MainText(time.Now(), STATE.LastDiff, powerSnapshot())
	// единственная кнопка — переключение режима звука
	kb := &tb.ReplyMarkup{InlineKeyboard: [][]tb.InlineButton{
		{soundButton(mode)},
	}}
	if utf16Len(text) > maxMessageLen {
		text = truncateText(text, maxMessageLen)
	}
	return text, kb
}

// utf16Len — длина строки в UTF-16 единицах (так Telegram считает лимит текста:
// эмодзи вне BMP, например 🔴, занимают 2 единицы).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// truncateText — обрезает строку до limit UTF-16 единиц (лимит Telegram на текст),
// не разрывая символы, и подставляет «…» на место остатка.
func truncateText(s string, limit int) string {
	const ellipsis = "…" // 1 единица UTF-16
	bodyLimit := limit - 1
	if bodyLimit <= 0 {
		return ellipsis
	}
	units := 0
	end := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > bodyLimit {
			end = i
			return s[:end] + ellipsis
		}
		units += w
	}
	return s
}

// --------------------------------------------------------------------------- //
// Вспомогательное
// --------------------------------------------------------------------------- //

// deleteQuietly удаляет сообщение, игнорируя любые ошибки Telegram
// (нет прав, старше 48 ч и т.д.). Вызывается с STATE.mu захваченным.
func deleteQuietly(b *tb.Bot, chatID int64, messageID *int) bool {
	if messageID == nil {
		return false
	}
	err := b.Delete(tb.StoredMessage{MessageID: strconv.Itoa(*messageID), ChatID: chatID})
	if err != nil {
		logger.Printf("Не удалось удалить %d/%d: %s", chatID, *messageID, err)
		return false
	}
	return true
}

// chatGone — чат недоступен насовсем (бот заблокирован/выгнан, чат не найден)
// -> отписываем.
func chatGone(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *tb.APIError
	if errors.As(err, &apiErr) {
		// 403 — бот заблокирован/выгнан; 400 + «chat not found» — чат удалён.
		if apiErr.Code == 403 {
			return true
		}
		if apiErr.Code == 400 && strings.Contains(strings.ToLower(apiErr.Description), "chat not found") {
			return true
		}
	}
	// Fallback: telebot для неизвестных кодов возвращает обычный error —
	// тогда остаётся только текстовый match.
	return strings.Contains(strings.ToLower(err.Error()), "chat not found")
}

// dropChat — убирает подписку и метку retry. Вызывается с STATE.mu захваченным.
func dropChat(chatID int64) {
	delete(STATE.Chats, chatID)
	delete(STATE.RetryLoud, chatID)
}

// --------------------------------------------------------------------------- //
// Громкое / тихое обновление и «сгорание»
// --------------------------------------------------------------------------- //

// sendLoud — новое сообщение СО ЗВУКОМ; старое удаляется только после успешной
// отправки. Возвращает: "ok" | "dropped" (чат убран/сменился) | "retry" (временный сбой).
// Вызывается с STATE.mu захваченным.
func sendLoud(b *tb.Bot, chatID int64, tracked *Tracked, text string, markup *tb.ReplyMarkup) string {
	var opts []any
	opts = append(opts, markup)
	// режим «Выключен» или «Ночной» в ночные часы — отправляем без звука
	if !soundActive(tracked.SoundMode, time.Now()) {
		opts = append(opts, tb.Silent)
	}
	sent, err := b.Send(tb.ChatID(chatID), text, opts...)
	if err != nil {
		if chatGone(err) {
			logger.Printf("Чат %d недоступен, отписываем: %s", chatID, err)
			dropChat(chatID)
			return "dropped"
		}
		logger.Printf("Громкая отправка в %d не удалась: %s", chatID, err)
		return "retry"
	}

	// пока шёл запрос, пользователь мог выполнить /stop или /start
	if STATE.Chats[chatID] != tracked {
		deleteQuietly(b, chatID, &sent.ID)
		return "dropped"
	}

	oldID := tracked.MessageID
	tracked.MessageID = &sent.ID
	tracked.CreatedAt = float64(time.Now().Unix())
	deleteQuietly(b, chatID, oldID)
	logger.Printf("Чат %d: отправлено громкое уведомление", chatID)
	return "ok"
}

// editChat — тихо редактирует карточку. True — если состояние изменилось.
// Вызывается с STATE.mu захваченным.
func editChat(b *tb.Bot, chatID int64, tracked *Tracked, text string, markup *tb.ReplyMarkup) bool {
	if tracked.MessageID == nil {
		return false
	}
	_, err := b.Edit(tb.StoredMessage{MessageID: strconv.Itoa(*tracked.MessageID), ChatID: chatID}, text, markup)
	if err != nil {
		var apiErr *tb.APIError
		if errors.As(err, &apiErr) && apiErr.Code == 400 &&
			strings.Contains(strings.ToLower(apiErr.Description), "not modified") {
			return false
		}
		if chatGone(err) {
			logger.Printf("Чат %d недоступен, отписываем: %s", chatID, err)
			dropChat(chatID)
			return true
		}
		if errors.As(err, &apiErr) && apiErr.Code == 400 {
			// сообщение удалено вручную / нельзя редактировать: подписка остаётся,
			// новое сообщение придёт при следующем изменении fact.update
			logger.Printf("Карточка %d/%d недоступна: %s", chatID, *tracked.MessageID, err)
			tracked.MessageID = nil
			return true
		}
		logger.Printf("Не удалось обновить чат %d: %s", chatID, err)
	}
	return false
}

// maintainChats — для каждого подписанного чата:
//
//  1. loud (расписание / sub_type) или ранее неудачная отправка -> громкое новое
//     сообщение;
//  2. message_id is None -> ждём следующего fact.update;
//  3. возраст >= EXPIRE_AFTER -> удаляем, message_id = None (подписка жива);
//  4. refresh (изменился fingerprint) -> тихое редактирование.
//
// Вызывается с STATE.mu захваченным.
func maintainChats(b *tb.Bot, loud, refresh bool) {
	reportReady := STATE.Report != nil
	now := time.Now()
	dirty := false

	for chatID, tracked := range STATE.Chats {
		if STATE.Chats[chatID] != tracked {
			continue
		}

		if reportReady && (loud || STATE.RetryLoud[chatID]) {
			text, markup := render(tracked.SoundMode)
			result := sendLoud(b, chatID, tracked, text, markup)
			if result == "retry" {
				STATE.RetryLoud[chatID] = true
			} else {
				delete(STATE.RetryLoud, chatID)
				dirty = true
			}
			continue
		}

		if tracked.MessageID == nil {
			continue
		}

		if now.Sub(time.Unix(int64(tracked.CreatedAt), 0)).Seconds() >= expireAfter {
			deleteQuietly(b, chatID, tracked.MessageID)
			tracked.MessageID = nil
			dirty = true
			logger.Printf("Чат %d: карточка сгорела, ждём следующего fact.update", chatID)
			continue
		}

		if reportReady && refresh {
			text, markup := render(tracked.SoundMode)
			dirty = editChat(b, chatID, tracked, text, markup) || dirty
		}
	}

	if dirty {
		saveState()
	}
}

// --------------------------------------------------------------------------- //
// Фоновый опрос ДТЭК
// --------------------------------------------------------------------------- //

// fpHasCurrentDays — есть ли в сохранённом отпечатке расписания строки за сегодня
// или будущие дни (то есть мы знаем актуальный график и «Нет данных» был бы ложью).
func fpHasCurrentDays(fp *string, now time.Time) bool {
	if fp == nil {
		return false
	}
	today := dateOnlyOf(now.In(kyivTZ))
	for _, line := range strings.Split(*fp, "\n") {
		datePart := line
		if i := strings.IndexByte(line, '|'); i >= 0 {
			datePart = line[:i]
		}
		d, err := time.ParseInLocation("02.01.2006", datePart, kyivTZ)
		if err != nil {
			continue
		}
		if !dateOnlyOf(d).Before(today) {
			return true
		}
	}
	return false
}

// jitter — случайная пауза в пределах interval ± 25%.
func jitter(interval time.Duration) time.Duration {
	return interval - interval/4 + rand.N(interval/2+1)
}

// pollLoop — бесконечный цикл: любые ошибки логируются, цикл не падает.
func pollLoop(b *tb.Bot, client *DtekClient, interval time.Duration) {
	for {
		loud := false
		subTypeAlert := false
		diffDirty := false
		reportDirty := false // принят новый отчёт (другой updateTimestamp/fact.update) — сохранить last_report
		var newReport *OutageReport

		report, err := client.FetchReport()
		if err != nil {
			// сеть, таймаут, смена формата и т.д.
			e := fmt.Sprintf("%T: %s", err, err.Error())
			STATE.mu.Lock()
			STATE.LastError = &e
			logger.Printf("Опрос ДТЭК не удался: %s", e)
		} else {
			STATE.mu.Lock()
			if report.IsEmpty() {
				// защита: пустые данные группы не показываем и не сохраняем —
				// остаются прошлые данные, сообщения и отпечатки не трогаем
				msg := "пустой ответ ДТЭК (нет группы/графика)"
				STATE.LastError = &msg
				STATE.EmptyStreak++
				if STATE.EmptyStreak == 1 {
					logger.Printf("ДТЭК вернул пустые данные по адресу — оставляем прежние")
				}
				// нет ни кэша, ни известного актуального графика (рестарт, график на новые
				// сутки ещё не опубликован), а группа дома в ответе есть — это честное
				// «данных нет», а не сбой: показываем «Нет данных» вместо вечного
				// «Данные ещё загружаются». Отпечатки/diff/громкость не трогаем.
				if STATE.Report == nil && len(report.Groups) > 0 &&
					!fpHasCurrentDays(STATE.LastScheduleFp, time.Now()) {
					STATE.Report = report
					logger.Printf("Кэша нет, график на сегодня не опубликован — показываем «Нет данных»")
				}
			} else {
				if STATE.EmptyStreak > 0 {
					logger.Printf("Данные ДТЭК снова получены (пустых ответов подряд: %d)", STATE.EmptyStreak)
					STATE.EmptyStreak = 0
				}
				STATE.LastError = nil

				scheduleFp := report.ScheduleFingerprint()
				// первое получение данных — только «базовая линия», без громкого уведомления
				scheduleChanged := report.ScheduleChangedSince(STATE.LastScheduleFp, time.Now())
				// изменился кортеж (текст, начало, конец): правка времени при том же тексте
				// тоже считается изменением (если время блока уже было сохранено)
				subTextChanged := !ptrEq(report.SubType, STATE.LastSubType)
				subWindowChanged := STATE.SubWindowKnown &&
					(!ptrEq(report.StartDate, STATE.LastSubStart) || !ptrEq(report.EndDate, STATE.LastSubEnd))
				subTypeChanged := subTextChanged || subWindowChanged
				// громко — только если блок появился/сменился/сдвинулся И его время выходит
				// за красные интервалы графика (или времени нет); окончание работ — тихо
				subTypeAlert = subTypeChanged &&
					report.SubType != nil && *report.SubType != "" &&
					report.SubTypeExceedsSchedule(time.Now())
				loud = scheduleChanged || subTypeAlert
				// защита от «задних чисел»: если новое fact_update раньше сохранённого,
				// данные устарели (техработы на сайте ДТЭК) — игнорируем отчёт целиком
				skipReport := false
				if STATE.LastFactUpdate != nil && report.FactUpdate != "" &&
					report.FactUpdate != "—" &&
					factUpdateLess(report.FactUpdate, *STATE.LastFactUpdate) {
					logger.Printf("fact_update откатилось: %s -> %s (игнорируем)",
						*STATE.LastFactUpdate, report.FactUpdate)
					skipReport = true
					// отчёт отброшен -> ни громкого уведомления, ни sub_type-алерта,
					// иначе старые данные будут слаться со звуком на каждом опросе
					loud = false
					subTypeAlert = false
				}
				if !skipReport {
					if loud {
						// «Было/Стало» фиксируется только при громком уведомлении и ДО того, как
						// last_schedule_fp / last_sub_* заменятся новыми. Тихие обновления diff не трогают.
						STATE.LastDiff = report.BuildDiff(
							STATE.LastScheduleFp, STATE.LastSubType,
							STATE.LastSubStart, STATE.LastSubEnd,
							subTypeAlert, time.Now(),
						)
						diffDirty = true
					} else if subTypeChanged && STATE.LastDiff != nil {
						// тихое исчезновение/смена sub_type: его запись в «Последнем
						// обновлении» устарела — вырезаем (секции расписания остаются)
						if nd := DropSubTypeSections(STATE.LastDiff); nd != STATE.LastDiff {
							STATE.LastDiff = nd
							diffDirty = true
						}
					}
					if STATE.Report == nil || STATE.Report.UpdateTimestamp != report.UpdateTimestamp ||
						STATE.Report.FactUpdate != report.FactUpdate {
						reportDirty = true
					}
					STATE.Report = report
					newReport = report
					if scheduleChanged {
						logger.Printf("Расписание изменилось:\n%s\n->\n%s",
							deref(STATE.LastScheduleFp), scheduleFp)
					}
					if subTypeChanged {
						suffix := ""
						if !subTypeAlert {
							suffix = " (тихо)"
						}
						logger.Printf("sub_type: %q [%s–%s] -> %q [%s–%s]%s",
							deref(STATE.LastSubType), deref(STATE.LastSubStart), deref(STATE.LastSubEnd),
							deref(report.SubType), deref(report.StartDate), deref(report.EndDate),
							suffix)
					}
				}
			}
		}

		// блок «Было/Стало» удаляется (last_diff = None), когда весь изменившийся интервал
		// ушёл в прошлое ИЛИ сменились календарные сутки; на новые сутки он не переносится
		if STATE.LastDiff != nil && !DiffIsActive(*STATE.LastDiff, time.Now()) {
			STATE.LastDiff = nil
			diffDirty = true
			saveState()
		}

		// Текст главного экрана зависит от времени (прошедшие интервалы скрываются),
		// поэтому сравниваем с тем, что реально показано в чатах, а не с прошлым отчётом.
		// Работает и на кэшированных данных (сбой сети, пустой ответ ДТЭК).
		var currentFp *string
		if STATE.Report != nil {
			fp := STATE.Report.Fingerprint(STATE.LastDiff, powerSnapshot())
			currentFp = &fp
		}
		refresh := currentFp != nil && !ptrEq(currentFp, STATE.RenderedFp)

		// обслуживание идёт и при сбоях ДТЭК (сгорание карточек не зависит от сети)
		maintainChats(b, loud, refresh && !loud)
		if currentFp != nil {
			STATE.RenderedFp = currentFp
		}
		if newReport != nil {
			newFp := newReport.ScheduleFingerprint()
			if !ptrEq(STATE.LastScheduleFp, &newFp) ||
				!ptrEq(STATE.LastSubType, newReport.SubType) ||
				!ptrEq(STATE.LastSubStart, newReport.StartDate) ||
				!ptrEq(STATE.LastSubEnd, newReport.EndDate) ||
				!STATE.SubWindowKnown || diffDirty || reportDirty {
				STATE.LastScheduleFp = &newFp
				STATE.LastSubType = newReport.SubType
				STATE.LastSubStart = newReport.StartDate
				STATE.LastSubEnd = newReport.EndDate
				STATE.SubWindowKnown = true
				saveState()
			}
			// запоминаем fact_update ВСЕГДА, когда принимаем отчёт (кроме «задних чисел»),
			// чтобы при следующих опросах сравнивать и ловить откаты
			if newReport.FactUpdate != "" && newReport.FactUpdate != "—" &&
				(STATE.LastFactUpdate == nil || factUpdateLess(*STATE.LastFactUpdate, newReport.FactUpdate)) {
				fu := newReport.FactUpdate
				STATE.LastFactUpdate = &fu
				saveState()
			}
		}
		// статус розетки: сохраняем подтверждённое состояние и время его начала,
		// чтобы «Сейчас: 🟢 06:25» не сбрасывалось на время рестарта бота
		if POWER != nil {
			if ps, since := POWER.Persisted(); ps != STATE.PowerState || since != STATE.PowerSince {
				STATE.PowerState, STATE.PowerSince = ps, since
				saveState()
			}
		}
		STATE.mu.Unlock()

		time.Sleep(jitter(interval))
	}
}

// --------------------------------------------------------------------------- //
// Хендлеры
// --------------------------------------------------------------------------- //

func cmdStart(b *tb.Bot, m *tb.Message) {
	if m.Chat == nil {
		return
	}
	chatID := m.Chat.ID
	// удаляем входящее сообщение с командой, чтобы чат оставался чистым
	b.Delete(m)

	STATE.mu.Lock()
	defer STATE.mu.Unlock()

	// сохраняем режим звука, если подписка уже была
	prevMode := soundOn
	if old := STATE.Chats[chatID]; old != nil {
		prevMode = old.SoundMode
	}

	text, markup := render(prevMode)
	sent, err := b.Send(tb.ChatID(chatID), text, markup)
	if err != nil {
		logger.Printf("Не удалось отправить карточку в чат %d: %s", chatID, err)
		return
	}

	// если подписка уже была — убираем прошлую карточку (если она ещё есть)
	if old := STATE.Chats[chatID]; old != nil {
		deleteQuietly(b, chatID, old.MessageID)
	}

	STATE.Chats[chatID] = &Tracked{MessageID: &sent.ID, CreatedAt: float64(time.Now().Unix()), SoundMode: prevMode}
	delete(STATE.RetryLoud, chatID)
	saveState()
}

func cmdStop(b *tb.Bot, m *tb.Message) {
	if m.Chat == nil {
		return
	}
	chatID := m.Chat.ID
	b.Delete(m)

	STATE.mu.Lock()
	defer STATE.mu.Unlock()

	tracked := STATE.Chats[chatID]
	if tracked == nil {
		return
	}
	dropChat(chatID)
	saveState()
	deleteQuietly(b, chatID, tracked.MessageID)
	// в чат больше ничего не отправляем
}

func onButton(b *tb.Bot, c *tb.Callback) {
	STATE.mu.Lock()
	defer STATE.mu.Unlock()

	message := c.Message // nil, если сообщение недоступно (слишком старое)
	if message == nil {
		b.Respond(c)
		return
	}
	chatID := message.Chat.ID
	tracked := STATE.Chats[chatID]

	mode := soundOn
	if tracked != nil {
		mode = tracked.SoundMode
	}

	// кнопка звука: меняем параметр пользователя и перерисовываем карточку
	// с обновлённой подписью кнопки.
	// Любой другой callback — кнопка из старого сообщения (например, удалённый
	// «📅 Прогноз» или «⬅️ Назад»): просто перерисовываем карточку, чтобы у неё
	// появилась актуальная клавиатура.
	if c.Data == muteToggle {
		if tracked == nil {
			b.Respond(c)
			return
		}
		tracked.SoundMode = nextSoundMode(tracked.SoundMode)
		mode = tracked.SoundMode
		saveState()
	}

	if STATE.Report == nil {
		b.Respond(c, &tb.CallbackResponse{Text: "Данные ещё загружаются…", ShowAlert: true})
		return
	}
	b.Respond(c)

	text, markup := render(mode)
	if _, err := b.Edit(message, text, markup); err != nil {
		var apiErr *tb.APIError
		if !(errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.Description), "not modified")) {
			logger.Printf("Не удалось редактировать сообщение: %s", err)
		}
	}
}

// --------------------------------------------------------------------------- //
// Жизненный цикл приложения
// --------------------------------------------------------------------------- //

func buildBot(token, street, house string, interval time.Duration) *tb.Bot {
	client := NewDtekClient(street, house, 60*time.Second)

	b, err := tb.NewBot(tb.Settings{
		Token: token,
		Poller: &tb.LongPoller{
			Timeout:        10 * time.Second,
			AllowedUpdates: []string{"message", "callback_query"},
		},
	})
	if err != nil {
		logger.Printf("Ошибка создания бота: %s", err)
		os.Exit(1)
	}

	b.Handle("/start", func(m *tb.Message) { cmdStart(b, m) })
	b.Handle("/stop", func(m *tb.Message) { cmdStop(b, m) })
	b.Handle(tb.OnCallback, func(c *tb.Callback) { onButton(b, c) })

	// post_init: запускаем фоновый опрос
	go func() {
		pollLoop(b, client, interval)
	}()

	// post_shutdown: по SIGINT/SIGTERM — останавливаем бота, закрываем клиент
	// и делаем финальный снимок состояния.
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		close(stopSignal)
		POWER.Stop() // nil-безопасно
		client.Close()
		b.Stop()
		STATE.mu.Lock()
		saveState()
		STATE.mu.Unlock()
	}()

	return b
}

func main() {
	loadDotEnv()

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "[-] Не задан TELEGRAM_BOT_TOKEN (переменная окружения или .env)")
		os.Exit(1)
	}

	street := os.Getenv("DTEK_STREET")
	house := os.Getenv("DTEK_HOUSE")
	if street == "" || house == "" {
		fmt.Fprintln(os.Stderr, "[-] Не заданы DTEK_STREET и/или DTEK_HOUSE (переменные окружения или .env)")
		os.Exit(1)
	}
	intervalSec, err := strconv.Atoi(envOr("POLL_INTERVAL", "60"))
	if err != nil {
		logger.Printf("POLL_INTERVAL=%q не число, использую 60", os.Getenv("POLL_INTERVAL"))
		intervalSec = 60
	}
	if intervalSec <= 0 {
		logger.Printf("POLL_INTERVAL=%d некорректен, использую 60", intervalSec)
		intervalSec = 60
	} else if intervalSec < minPollIntervalSec {
		logger.Printf("POLL_INTERVAL=%d слишком мал, использую %d", intervalSec, minPollIntervalSec)
		intervalSec = minPollIntervalSec
	}
	interval := time.Duration(intervalSec) * time.Second

	loadState(stateFile())
	initPower()

	bot := buildBot(token, street, house, interval)
	bot.Start()
}

// initPower запускает MQTT-подписчик статуса розетки, если задан MQTT_BROKER.
// Без него бот работает как раньше (блок «Сейчас» просто не показывается).
// Сбой MQTT бота не роняет: paho переподключается в фоне.
func initPower() {
	cfg := mqttclient.Config{
		Broker: os.Getenv("MQTT_BROKER"),
		User:   os.Getenv("MQTT_USER"),
		Pass:   os.Getenv("MQTT_PASS"),
		Topic:  os.Getenv("MQTT_TOPIC"),
	}
	if s := os.Getenv("MQTT_STALE_AFTER"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			cfg.StaleAfter = time.Duration(n) * time.Second
		} else {
			logger.Printf("MQTT_STALE_AFTER=%q некорректен, использую значение по умолчанию", s)
		}
	}
	if s := os.Getenv("MQTT_CONFIRM_AFTER"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			cfg.ConfirmAfter = time.Duration(n) * time.Second
		} else {
			logger.Printf("MQTT_CONFIRM_AFTER=%q некорректен, использую значение по умолчанию", s)
		}
	}
	cl := mqttclient.New(cfg, logger)
	if cl == nil {
		logger.Printf("MQTT_BROKER не задан — блок «Сейчас» (статус розетки) отключён")
		return
	}
	STATE.mu.Lock()
	ps, since := STATE.PowerState, STATE.PowerSince
	STATE.mu.Unlock()
	cl.Restore(ps, since)
	POWER = cl
	cl.Start()
	logger.Printf("MQTT: подписчик статуса розетки запущен (%s)", cfg.Broker)
}

// stopSignal — сигнал штатной остановки (SIGINT/SIGTERM).
var stopSignal = make(chan struct{})

// --------------------------------------------------------------------------- //
// Вспомогательные
// --------------------------------------------------------------------------- //

// factUpdateLayout — формат, в котором formatTimestamp хранит fact_update.
const factUpdateLayout = "02.01.2006 15:04"

// factUpdateLess: true, только если обе даты распарсились и a раньше b.
// При ошибке разбора возвращаем false, чтобы не отбрасывать отчёт зря.
func factUpdateLess(a, b string) bool {
	ta, errA := time.Parse(factUpdateLayout, a)
	tbv, errB := time.Parse(factUpdateLayout, b)
	if errA != nil || errB != nil {
		return false
	}
	return ta.Before(tbv)
}

// ptrEq — сравнение *string по значению (nil == nil, иначе по содержимому).
func ptrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// deref — значение *string, либо "" если nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// strOrNil — непустая строка -> *string, иначе nil.
func strOrNil(v any) *string {
	if s, ok := v.(string); ok && s != "" {
		return &s
	}
	return nil
}

// loadDotEnv — минимальный аналог python-dotenv: читает .env и подставляет
// переменные, если они ещё не заданы в окружении. Ищет .env в текущей рабочей
// директории (как python-dotenv), а затем — рядом с бинарником (для dtek.exe,
// запущенного из каталога проекта).
func loadDotEnv() {
	var path string
	if wd, err := os.Getwd(); err == nil {
		path = filepath.Join(wd, ".env")
	} else {
		path = filepath.Join(filepath.Dir(mustExe()), ".env")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// fallback: рядом с исполняемым файлом
		alt := filepath.Join(filepath.Dir(mustExe()), ".env")
		if alt != path {
			data, err = os.ReadFile(alt)
		}
	}
	if err != nil {
		return
	}
	// убираем UTF-8 BOM, если он есть (Windows-редакторы часто его добавляют)
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		// снимаем необязательные кавычки
		val = strings.TrimPrefix(val, `"`)
		val = strings.TrimSuffix(val, `"`)
		if _, ok := os.LookupEnv(key); !ok {
			os.Setenv(key, val)
		}
	}
}

func mustExe() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return exe
}
