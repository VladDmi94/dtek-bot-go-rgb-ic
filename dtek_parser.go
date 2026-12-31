// dtek_parser.go — клиент и парсер данных об отключениях ДТЭК (КЭМ).
// Go-аналог dtek_parser.py.
//
// Тег ajax: при сборке с -tags ajax этот файл не участвует —
// собирается самостоятельный тестовый скрипт ajax.go (его func main).
//go:build !ajax

package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/enetx/g"
	"github.com/enetx/surf"

	"dtek/pkg/mqttclient"
)

// kyivTZ — Europe/Kyiv; при отсутствии базы часовых зон (Windows без tzdata)
// fallback на летнее время (UTC+3).
var kyivTZ = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		return time.FixedZone("Europe/Kyiv", 3*3600)
	}
	return loc
}()

// dateOnly — дата без времени (для «сегодня», «день начала», и т.п.).
type dateOnly struct {
	Year  int
	Month time.Month
	Day   int
}

// dateOnlyOf — dateOnly из time.Time.
func dateOnlyOf(t time.Time) dateOnly {
	return dateOnly{t.Year(), t.Month(), t.Day()}
}

// Time — dateOnly как time.Time в полночь (Europe/Kyiv).
func (d dateOnly) Time() time.Time {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, kyivTZ)
}

// Before — лексикографическое сравнение дат.
func (d dateOnly) Before(b dateOnly) bool {
	if d.Year != b.Year {
		return d.Year < b.Year
	}
	if d.Month != b.Month {
		return d.Month < b.Month
	}
	return d.Day < b.Day
}

// Format — дата в формате "02.01.2006".
func (d dateOnly) Format() string {
	return fmt.Sprintf("%02d.%02d.%04d", d.Day, int(d.Month), d.Year)
}

// Weekday — 0 = Понедельник … 6 = Воскресенье (индекс в weekdaysRU).
func (d dateOnly) Weekday() int {
	return (int(d.Time().Weekday()) + 6) % 7
}

const (
	baseURL     = "https://www.dtek-kem.com.ua"
	mainPageURL = baseURL + "/ua/shutdowns"
	dtekAjaxURL = baseURL + "/ua/ajax"
)

var emptyValues = map[string]bool{"": true, "—": true, "-": true, "–": true}

// Собственное упрощённое отображение (без украинских названий из preset)
const (
	on      = "🟢"
	off     = "🔴"
	maybe   = "🟡"
	unknown = "⚪"
)

// код статуса ДТЭК -> (первая половина часа, вторая половина часа)
var statusHalves = map[string][2]string{
	"yes":     {on, on},
	"no":      {off, off},
	"maybe":   {maybe, maybe},
	"first":   {off, on},   // света не будет первые 30 мин
	"second":  {on, off},   // света не будет вторые 30 мин
	"mfirst":  {maybe, on}, // возможно не будет первые 30 мин
	"msecond": {on, maybe}, // возможно не будет вторые 30 мин
}

// dayTitle — заголовок дня в графике: «Сегодня:», «Завтра:» или «ДД.ММ.ГГГГ:»
// для любой другой даты (послезавтра и позже). Сравнение идёт с датой now.
func dayTitle(ddmmyyyy string, now time.Time) string {
	t, err := time.Parse("02.01.2006", ddmmyyyy)
	if err != nil {
		return ddmmyyyy + ":"
	}
	n := now.In(kyivTZ)
	base := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	switch int(t.Sub(base).Hours() / 24) {
	case 0:
		return "Сегодня:"
	case 1:
		return "Завтра:"
	}
	return ddmmyyyy + ":"
}

var weekdaysRU = []string{
	"Понедельник", "Вторник", "Среда", "Четверг", "Пятница", "Суббота", "Воскресенье",
}

// DtekError — ошибка получения или разбора данных ДТЭК.
type DtekError struct{ msg string }

func (e *DtekError) Error() string { return e.msg }

func dtekErrorf(format string, args ...any) error {
	// fmt.Errorf (а не Sprintf) корректно обрабатывает %w — оборачивает ошибку.
	return fmt.Errorf(format, args...)
}

// --------------------------------------------------------------------------- //
// Модель данных
// --------------------------------------------------------------------------- //

// Interval — один интервал (полчаса/час) со статусом.
type Interval struct {
	Start  string
	End    string
	Status string // 🟢 / 🔴 / 🟡
}

// Line — лаконичная строка (главный экран).
func (iv Interval) Line() string {
	return iv.Status + " " + iv.Start + "–" + iv.End
}

func (iv Interval) durationMinutes() int {
	return toMinutes(iv.End) - toMinutes(iv.Start)
}

// LineWithDuration — строка с « · <длительность>» (только для 🔴-интервалов).
func (iv Interval) LineWithDuration() string {
	if iv.Status == off {
		return iv.Line() + " · " + formatDuration(iv.durationMinutes())
	}
	return iv.Line()
}

// GroupDay — данные одной группы на день.
type GroupDay struct {
	Group string
	Title string
	Hours []Interval
}

// Summary — соседние слоты с одинаковым статусом, склеенные в интервалы.
func (g *GroupDay) Summary() []Interval {
	merged := []Interval{}
	for _, h := range g.Hours {
		if len(merged) > 0 && merged[len(merged)-1].Status == h.Status && merged[len(merged)-1].End == h.Start {
			merged[len(merged)-1] = Interval{merged[len(merged)-1].Start, h.End, h.Status}
		} else {
			merged = append(merged, Interval{h.Start, h.End, h.Status})
		}
	}
	return merged
}

// Upcoming — интервалы, которые ещё не закончились: iv.end > now (в минутах от 00:00).
// nowMinutes < 0 — фильтр отключён, возвращается весь график.
func (g *GroupDay) Upcoming(nowMinutes int) []Interval {
	if nowMinutes < 0 {
		return g.Summary()
	}
	summary := g.Summary()
	out := []Interval{}
	for _, iv := range summary {
		if toMinutes(iv.End) > nowMinutes {
			out = append(out, iv)
		}
	}
	return out
}

// Day — один день фактических данных.
type Day struct {
	Ts      int64
	Date    string // DD.MM.YYYY (Europe/Kyiv)
	Weekday string
	IsToday bool
	Groups  []GroupDay
	Offset  int // дней относительно «сегодня»: 0 — сегодня, 1 — завтра, <0 — прошедшие
}

// OutageReport — разобранный ответ ДТЭК.
type OutageReport struct {
	House           string
	UpdateTimestamp string
	SubType         *string
	StartDate       *string
	EndDate         *string
	Groups          []string
	FactUpdate      string
	Days            []Day
	TodayDate       *dateOnly // «сегодня» по fact.today (Europe/Kyiv)
}

// Today — сегодняшний Day или nil.
func (r *OutageReport) Today() *Day {
	for i := range r.Days {
		if r.Days[i].IsToday {
			return &r.Days[i]
		}
	}
	return nil
}

// HasSchedule — есть ли хотя бы один интервал расписания для групп нашего дома.
func (r *OutageReport) HasSchedule() bool {
	for _, d := range r.Days {
		for _, g := range d.Groups {
			if len(g.Hours) > 0 {
				return true
			}
		}
	}
	return false
}

// IsEmpty — «пустой» ответ ДТЭК (типичный сбой: sub_type_reason = [] и нет ни
// графика, ни причины). Такие отчёты нельзя показывать и сохранять — они
// затёрли бы актуальные данные.
func (r *OutageReport) IsEmpty() bool {
	return !r.HasSchedule() && r.SubType == nil
}

func (r *OutageReport) dayByDate(d dateOnly) *Day {
	key := d.Format()
	for i := range r.Days {
		if r.Days[i].Date == key {
			return &r.Days[i]
		}
	}
	return nil
}

// coveredByRed — отрезок [a, b] (минуты) целиком внутри объединения
// 🔴-интервалов дня (все группы).
func coveredByRed(day *Day, a, b int) bool {
	reds := []int{}
	for _, g := range day.Groups {
		for _, iv := range g.Summary() {
			if iv.Status == off {
				reds = append(reds, toMinutes(iv.Start), toMinutes(iv.End))
			}
		}
	}
	sort.Ints(reds)
	merged := [][2]int{}
	for i := 0; i < len(reds); i += 2 {
		x, y := reds[i], reds[i+1]
		if len(merged) > 0 && x <= merged[len(merged)-1][1] {
			if y > merged[len(merged)-1][1] {
				merged[len(merged)-1][1] = y
			}
		} else {
			merged = append(merged, [2]int{x, y})
		}
	}
	for _, m := range merged {
		if m[0] <= a && b <= m[1] {
			return true
		}
	}
	return false
}

// SubTypeExceedsSchedule — True, если интервал верхнего блока (start_date–end_date)
// НЕ полностью лежит в «красных» (🔴) интервалах графика — тогда нужно громкое
// уведомление.
//
// Интервал, переходящий через полночь, распиливается по дням:
// 23:00–01:00 -> [23:00–24:00] в день N и [00:00–01:00] в день N+1; каждая часть
// проверяется по 🔴-интервалам СВОЕГО дня. Нет данных на нужный день -> true.
//
// True также, когда нет точного времени (start_date или end_date пуст)
// или даты противоречивы. false — только если покрыты все части.
//
// Прошедшая часть окна (до now) в проверке НЕ участвует: она нужна только для
// решения «громко/тихо» (на сам текст сообщения не влияет). Окно, целиком ушедшее
// в прошлое, -> false (звук уже не нужен).
func (r *OutageReport) SubTypeExceedsSchedule(now time.Time) bool {
	now = now.In(kyivTZ)
	nowDay := dateOnly{Year: now.Year(), Month: now.Month(), Day: now.Day()}
	nowMin := now.Hour()*60 + now.Minute()

	startT := extractTime(r.StartDate)
	endT := extractTime(r.EndDate)
	if startT == nil || endT == nil {
		return true
	}
	startDay, endDay, s, e, ok := windowSpan(r.StartDate, r.EndDate, r.TodayDate)
	if !ok {
		return true
	}
	if endDay.Before(*startDay) || (sameDay(*endDay, *startDay) && e <= s) {
		return true
	}

	for n := 0; n <= daysBetween(*startDay, *endDay); n++ {
		d := addDays(*startDay, n)
		a := s
		if !sameDay(d, *startDay) {
			a = 0
		}
		b := e
		if !sameDay(d, *endDay) {
			b = 24 * 60
		}
		// прошедшая часть: день раньше сегодняшнего — пропускаем целиком,
		// сегодняшний — поджимаем начало до текущей минуты
		if d.Before(nowDay) {
			continue
		}
		if sameDay(d, nowDay) {
			if a < nowMin {
				a = nowMin
			}
			if b <= a {
				continue
			}
		}
		day := r.dayByDate(d)
		if day == nil || !coveredByRed(day, a, b) {
			return true
		}
	}
	return false
}

// --------------------------------------------------------------------------- //
// diff последнего громкого изменения
// --------------------------------------------------------------------------- //

// redsByDate — сегодня и будущие дни: {ДД.ММ.ГГГГ: {(старт, конец) 🔴-интервалов всех групп}}.
func (r *OutageReport) redsByDate() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, day := range r.Days {
		if day.Offset < 0 {
			continue
		}
		reds, ok := out[day.Date]
		if !ok {
			reds = map[string]bool{}
			out[day.Date] = reds
		}
		for _, g := range day.Groups {
			for _, iv := range g.Summary() {
				if iv.Status == off {
					reds[iv.Start+"-"+iv.End] = true
				}
			}
		}
	}
	return out
}

// BuildDiff — снимок изменения для блока «Было/Стало». Вызывается ТОЛЬКО при
// громком уведомлении, ДО того как предыдущие отпечатки заменены новыми.
//
//   - график: сравниваются 🔴-интервалы по датам (предыдущие берутся из
//     канонического отпечатка расписания); Было = исчезнувшие, Стало =
//     появившиеся интервалы;
//   - subType (includeSubType=true, т.е. сработал sub_type-алерт): окно «📢»
//     до/после;
//   - в снимок попадают только интервалы с end > now; прошедшие игнорируются.
//
// Формат (JSON-совместимый, хранится в state.json как `last_diff`):
//
//	{"day": "ДД.ММ.ГГГГ" (сутки записи; со сменой суток diff сбрасывается, не сдвигается),
//	 "until": <unix-время конца последнего изменившегося интервала>,
//	 "sections": [{"kind": "schedule", "date": "ДД.ММ.ГГГГ", "before": [[s, e]], "after": [[s, e]]},
//	             {"kind": "sub_type", "title": "...", "before": [[s, e]], "after": [[s, e]]}]}
//
// Нет ни одного будущего изменения -> nil.
func (r *OutageReport) BuildDiff(prevFp, prevSubType, prevSubStart, prevSubEnd *string, includeSubType bool, now time.Time) *map[string]any {
	now = now.In(kyivTZ)
	today := r.TodayDate
	if today == nil {
		today = &dateOnly{Year: now.Year(), Month: now.Month(), Day: now.Day()}
	}
	sections := []map[string]any{}
	ends := []time.Time{}

	if prevFp != nil { // нет прошлого отпечатка — это базовая линия, сравнивать не с чем
		beforeAll := redsFromFingerprint(*prevFp)
		afterAll := r.redsByDate()
		dates := []string{}
		for d := range beforeAll {
			dates = append(dates, d)
		}
		for d := range afterAll {
			if _, ok := beforeAll[d]; !ok {
				dates = append(dates, d)
			}
		}
		sort.Slice(dates, func(i, j int) bool {
			di, _ := time.Parse("02.01.2006", dates[i])
			dj, _ := time.Parse("02.01.2006", dates[j])
			return di.Before(dj)
		})
		for _, d := range dates {
			dDate, _ := time.Parse("02.01.2006", d)
			dd := dateOnly{Year: dDate.Year(), Month: dDate.Month(), Day: dDate.Day()}
			if dd.Before(*today) {
				continue
			}
			b, a := beforeAll[d], afterAll[d]
			var removed, added []string
			for _, key := range sortedKeys(b) {
				if !a[key] {
					_, end := splitRange(key)
					if intervalEndDT(d, end).After(now) {
						removed = append(removed, key)
					}
				}
			}
			for _, key := range sortedKeys(a) {
				if !b[key] {
					_, end := splitRange(key)
					if intervalEndDT(d, end).After(now) {
						added = append(added, key)
					}
				}
			}
			if len(removed) == 0 && len(added) == 0 {
				continue
			}
			sec := map[string]any{
				"kind":   "schedule",
				"date":   d,
				"before": pairs(removed),
				"after":  pairs(added),
			}
			sections = append(sections, sec)
			for _, key := range append(append([]string{}, removed...), added...) {
				_, end := splitRange(key)
				ends = append(ends, intervalEndDT(d, end))
			}
		}
	}

	if includeSubType && r.SubType != nil {
		newW := window(r.StartDate, r.EndDate)
		newEnd := windowEnd(r.StartDate, r.EndDate, *today)
		if newW != [2]string{} && newEnd != nil && newEnd.After(now) {
			before := [][]string{}
			if prevSubType != nil {
				oldW := window(prevSubStart, prevSubEnd)
				oldEnd := windowEnd(prevSubStart, prevSubEnd, *today)
				if oldW != [2]string{} && !samePair(oldW, newW) && oldEnd != nil && oldEnd.After(now) {
					before = append(before, []string{oldW[0], oldW[1]})
					ends = append(ends, *oldEnd)
				}
			}
			sections = append(sections, map[string]any{
				"kind":   "sub_type",
				"title":  *r.SubType,
				"before": before,
				"after":  [][]string{{newW[0], newW[1]}},
			})
			ends = append(ends, *newEnd)
		}
	}

	if len(sections) == 0 {
		return nil
	}
	maxEnd := ends[0]
	for _, e := range ends[1:] {
		if e.After(maxEnd) {
			maxEnd = e
		}
	}
	res := map[string]any{
		"day":         now.Format("02.01.2006"),
		"until":       int(maxEnd.Unix()),
		"sections":    sections,
		"fact_update": r.FactUpdate,
		// момент, когда бот сам зафиксировал изменение (Киев) — его показываем в
		// «Последнее обновление»; fact_update остаётся только для защиты от отката
		"detected_at": now.Format("02.01.2006 15:04"),
	}
	return &res
}

// overlaps — строгое пересечение двух интервалов (касание в одной точке —
// НЕ пересечение): a.start < b.end && b.start < a.end.
func overlaps(a, b []string) bool {
	return toMinutes(a[0]) < endMinutes(b[1]) && toMinutes(b[0]) < endMinutes(a[1])
}

// activeDiffIntervals — попарное исчезновение интервалов в секции diff.
//
// Интервалы before/after, которые пересекаются, образуют связную компоненту
// (пару); компонента исчезает целиком, когда max(концов всех интервалов в
// ней) уходит в прошлое. Одиночный интервал (без пересечений) исчезает по
// своему end. Возвращает подмножества before/after, чей конец ещё в будущем.
//
// dayStr — «ДД.ММ.ГГГГ» даты секции (для schedule — sec["date"], для
// sub_type — дата сегодняшних суток); now — текущий момент (Europe/Kyiv).
func activeDiffIntervals(before, after [][]string, dayStr string, now time.Time) (activeBefore, activeAfter [][]string) {
	nB, nA := len(before), len(after)
	if nB == 0 && nA == 0 {
		return nil, nil
	}
	// union-find по nB+nA узлам; рёбра — пересечения before[i] × after[j]
	parent := make([]int, nB+nA)
	for i := range parent {
		parent[i] = i
	}
	var find func(x int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(x, y int) {
		px, py := find(x), find(y)
		if px != py {
			parent[px] = py
		}
	}
	for i := 0; i < nB; i++ {
		for j := 0; j < nA; j++ {
			if overlaps(before[i], after[j]) {
				union(i, nB+j)
			}
		}
	}
	// конец каждого узла (unix) — для max по компоненте
	endUnix := make([]int64, nB+nA)
	for i := 0; i < nB; i++ {
		endUnix[i] = intervalEndDT(dayStr, before[i][1]).Unix()
	}
	for j := 0; j < nA; j++ {
		endUnix[nB+j] = intervalEndDT(dayStr, after[j][1]).Unix()
	}
	nowUnix := now.Unix()
	// max-конец по каждой компоненте
	compMax := map[int]int64{}
	for i := 0; i < nB+nA; i++ {
		root := find(i)
		if e, ok := compMax[root]; !ok || endUnix[i] > e {
			compMax[root] = endUnix[i]
		}
	}
	for i := 0; i < nB; i++ {
		if compMax[find(i)] > nowUnix {
			activeBefore = append(activeBefore, before[i])
		}
	}
	for j := 0; j < nA; j++ {
		if compMax[find(nB+j)] > nowUnix {
			activeAfter = append(activeAfter, after[j])
		}
	}
	return activeBefore, activeAfter
}

// diffLines — строки блока «Было/Стало» (пусто, если diff нет или всё изменённое
// уже в прошлом).
//
// Уровни: причина (без двоеточия) — 2 пробела, «Было/Стало/Добавлено» — 4,
// интервалы — 6. Для изменения графика на СЕГОДНЯ строки причины нет, и
// подписи поднимаются на уровень выше (2 / 4). Нет «Было» (старых данных не
// было) — подпись «Добавлено:», иначе «Стало:».
// Diff действует только в сутки записи (см. DiffIsActive), поэтому
// «сегодня/завтра» здесь определяются без какой-либо адаптации к новым суткам.
//
// Интервалы исчезают попарно: пересекающиеся before/after образуют компоненту,
// которая уходит в прошлое целиком (по max своих концов); одиночный интервал —
// по своему end (см. activeDiffIntervals).
func (r *OutageReport) diffLines(diff *map[string]any, now time.Time) []string {
	if diff == nil || !DiffIsActive(*diff, now) {
		return []string{}
	}
	now = now.In(kyivTZ)
	today := r.TodayDate
	if today == nil {
		today = &dateOnly{Year: now.Year(), Month: now.Month(), Day: now.Day()}
	}
	out := []string{}
	secs := (*diff)["sections"].([]map[string]any)
	for _, sec := range secs {
		kind := sec["kind"].(string)
		var base int
		var fmtIv func(iv []string) string
		var dayStr string
		var header string // заголовок секции — выводится, только если под ним есть строки
		var body []string // живые интервалы секции
		if kind == "schedule" {
			dayStr = sec["date"].(string)
			dDate, _ := time.Parse("02.01.2006", dayStr)
			dd := dateOnly{Year: dDate.Year(), Month: dDate.Month(), Day: dDate.Day()}
			var label string
			if sameDay(dd, *today) {
				label = "График на сегодня"
			} else if sameDay(dd, addDays(*today, 1)) {
				label = "График на завтра"
			} else {
				label = fmt.Sprintf("График на %s", dayStr)
			}
			header = "  " + label
			base = 4
			fmtIv = func(iv []string) string {
				mins := toMinutes(iv[1]) - toMinutes(iv[0])
				return off + " " + iv[0] + "–" + iv[1] + " · " + formatDuration(mins)
			}
		} else {
			dayStr = today.Format()
			header = "  " + sec["title"].(string)
			base = 4
			fmtIv = func(iv []string) string { return "📢 " + iv[0] + "–" + iv[1] }
		}
		pad, padIv := strings.Repeat(" ", base), strings.Repeat(" ", base+2)
		before := sec["before"].([][]string)
		after := sec["after"].([][]string)
		activeBefore, activeAfter := activeDiffIntervals(before, after, dayStr, now)
		if len(before) > 0 && len(after) == 0 {
			// только «Было» — интервал удалён, показываем под «Удалено:»
			if len(activeBefore) > 0 {
				body = append(body, pad+"Удалено:")
				for _, iv := range activeBefore {
					body = append(body, padIv+fmtIv(iv))
				}
			}
		} else if len(before) == 0 {
			// только «Стало» — интервал добавлен, показываем под «Добавлено:»
			if len(activeAfter) > 0 {
				body = append(body, pad+"Добавлено:")
				for _, iv := range activeAfter {
					body = append(body, padIv+fmtIv(iv))
				}
			}
		} else {
			// оба непустые — «Было:» и «Стало:» (попарно исчезают по max end)
			if len(activeBefore) > 0 {
				body = append(body, pad+"Было:")
				for _, iv := range activeBefore {
					body = append(body, padIv+fmtIv(iv))
				}
			}
			if len(activeAfter) > 0 {
				body = append(body, pad+"Стало:")
				for _, iv := range activeAfter {
					body = append(body, padIv+fmtIv(iv))
				}
			}
		}
		// секция, где все интервалы уже в прошлом, исчезает целиком (с заголовком)
		if len(body) > 0 {
			out = append(out, header)
			out = append(out, body...)
		}
	}
	return out
}

// --------------------------------------------------------------------------- //
// Текст главного экрана
// --------------------------------------------------------------------------- //

// dayLines — строки интервалов дня: без отступа, два пробела в конце строки
// (чтобы Telegram корректно рендерил переносы), длительность только у 🔴.
// При нескольких группах перед интервалами выводится заголовок группы.
// Пустой результат — у дня нет ни одного интервала для показа.
func dayLines(groups [][2]any) []string {
	anyIvs := false
	for _, g := range groups {
		if len(g[1].([]Interval)) > 0 {
			anyIvs = true
		}
	}
	if !anyIvs {
		return []string{}
	}
	multi := len(groups) > 1
	lines := []string{}
	for _, g := range groups {
		gd := g[0].(*GroupDay)
		ivs := g[1].([]Interval)
		if multi {
			lines = append(lines, gd.Title+":")
		}
		if len(ivs) == 0 {
			lines = append(lines, "Нет данных  ")
		}
		for _, iv := range ivs {
			lines = append(lines, iv.LineWithDuration()+"  ")
		}
	}
	return lines
}

// rebasedTo — копия отчёта, где «сегодня» и смещения дней (Offset/IsToday)
// пересчитаны от РЕАЛЬНОЙ даты now, а не от fact.today из момента получения
// отчёта. Нужна для кэшированных данных: после полуночи (ДТЭК ещё не отдал график
// на новые сутки, ответ пустой или «откатился») вчерашний «сегодня» не должен
// выдаваться за сегодняшний — он становится прошедшим днём и не показывается,
// а бывший «завтра» становится «сегодня». Если отчёт уже актуален — возвращается
// он сам (без копирования).
func (r *OutageReport) rebasedTo(now time.Time) *OutageReport {
	real := dateOnlyOf(now.In(kyivTZ))
	if r.TodayDate != nil && sameDay(*r.TodayDate, real) {
		return r
	}
	cp := *r
	cp.TodayDate = &real
	cp.Days = make([]Day, len(r.Days))
	for i, d := range r.Days {
		cp.Days[i] = d
		dt, err := time.ParseInLocation("02.01.2006", d.Date, kyivTZ)
		if err != nil {
			continue
		}
		dd := dateOnlyOf(dt)
		cp.Days[i].Offset = daysBetween(real, dd)
		cp.Days[i].IsToday = sameDay(dd, real)
	}
	return &cp
}

func (r *OutageReport) dayByOffset(offset int) *Day {
	for i := range r.Days {
		if r.Days[i].Offset == offset {
			return &r.Days[i]
		}
	}
	return nil
}

// MainText — универсальный главный экран: блок «Сейчас» (статус электричества с
// розетки, скрыт при отсутствии связи с роутером) + блок «Сегодня» (без
// закончившихся интервалов) + блок «Завтра» (только если на завтра есть данные)
// + подвал с двумя штампами времени.
//
// power — снимок статуса розетки (mqttclient); нулевой Snapshot = блока «Сейчас» нет.
//
// diff — снимок последнего громкого изменения (см. BuildDiff): выводится под
// «Фактически обновлено» и сгорает, когда весь изменившийся интервал уходит в
// прошлое. now можно передать для тестов; по умолчанию — now(kyivTZ).
func (r *OutageReport) MainText(now time.Time, diff *map[string]any, power mqttclient.Snapshot) string {
	now = now.In(kyivTZ)
	// окно sub_type считаем от «сегодня» ИЗ ОТЧЁТА (до пересчёта): start/end без даты
	// относятся к дню получения данных
	subToday := dateOnlyOf(now)
	if r.TodayDate != nil {
		subToday = *r.TodayDate
	}
	subEnded := false
	if r.SubType != nil {
		if end := windowEnd(r.StartDate, r.EndDate, subToday); end != nil && !now.Before(*end) {
			subEnded = true // окно закончилось (ДТЭК убрал блок, а в кэше он остался)
		}
	}
	// «сегодня» всегда считается от реального времени: данные, полученные до
	// полуночи, после неё не выдаются за сегодняшние (см. rebasedTo)
	r = r.rebasedTo(now)
	nowMin := now.Hour()*60 + now.Minute()

	lines := []string{}

	if r.SubType != nil && !subEnded {
		// «📢 16:25–17:30» — только время, без дат; строка выводится, если
		// известны оба времени
		startT := extractTime(r.StartDate)
		endT := extractTime(r.EndDate)
		if startT != nil && endT != nil {
			lines = append(lines, "📢 "+*startT+"–"+*endT)
		}
		lines = append(lines, *r.SubType)
		lines = append(lines, "")
	}

	// «Сейчас»: статус электричества с розетки. Только тихие обновления: блок входит
	// в текст карточки (fingerprint), но не участвует в решении «громко/тихо».
	lines = append(lines, mqttclient.FormatBlock(power, kyivTZ, now)...)

	today := r.dayByOffset(0)
	var todayLines []string
	if today != nil {
		pairs := [][2]any{}
		for i := range today.Groups {
			pairs = append(pairs, [2]any{&today.Groups[i], today.Groups[i].Upcoming(nowMin)})
		}
		todayLines = dayLines(pairs)
	}

	tomorrow := r.dayByOffset(1)
	var tomorrowLines []string
	if tomorrow != nil {
		pairs := [][2]any{}
		for i := range tomorrow.Groups {
			pairs = append(pairs, [2]any{&tomorrow.Groups[i], tomorrow.Groups[i].Summary()})
		}
		tomorrowLines = dayLines(pairs)
	}

	if len(todayLines) == 0 && len(tomorrowLines) == 0 {
		// нет ни сегодняшнего, ни завтрашнего графика: без заголовков и разделителей
		lines = append(lines, "Нет данных  ")
	} else {
		todayDate := now.Format("02.01.2006")
		if today != nil {
			todayDate = today.Date
		}
		lines = append(lines, dayTitle(todayDate, now))
		if len(todayLines) > 0 {
			lines = append(lines, todayLines...)
		} else {
			lines = append(lines, "Нет данных  ")
		}
		// раздел «Завтра» выводится только если на завтра есть данные
		if len(tomorrowLines) > 0 {
			tomorrowDate := ""
			if tomorrow != nil {
				tomorrowDate = tomorrow.Date
			} else {
				base := r.TodayDate
				if base == nil {
					base = &dateOnly{Year: now.Year(), Month: now.Month(), Day: now.Day()}
				}
				tomorrowDate = addDays(*base, 1).Format()
			}
			lines = append(lines, "", dayTitle(tomorrowDate, now))
			lines = append(lines, tomorrowLines...)
		}
	}

	// «Последнее обновление» показываем только если есть блок «Было/Стало»;
	// время берётся из diff (detected_at — момент, когда бот зафиксировал изменение), а не из r.FactUpdate
	diffLines := r.diffLines(diff, now)
	if len(diffLines) > 0 {
		factUpdate := r.FactUpdate
		if diff != nil {
			if da, ok := (*diff)["detected_at"].(string); ok && da != "" {
				factUpdate = da // время фиксации изменения ботом
			} else if fu, ok := (*diff)["fact_update"].(string); ok && fu != "" {
				factUpdate = fu // старые diff из state.json без detected_at
			}
		}
		lines = append(lines, "", "Последнее обновление:", factUpdate)
		lines = append(lines, diffLines...)
	}
	lines = append(lines, "", "Обновлено:", r.UpdateTimestamp)
	return strings.Join(lines, "\n")
}

// DetailsText — устарело: экран «Подробнее» объединён с главным. Алиас к MainText.
func (r *OutageReport) DetailsText() string {
	return r.MainText(time.Now().In(kyivTZ), nil, mqttclient.Snapshot{})
}

// Fingerprint — отпечаток ТЕКСТА сообщения (включая подвал «Обновлено»).
//
// MainText зависит от текущего времени, поэтому отпечаток меняется, когда
// очередной интервал заканчивается — это даёт тихое редактирование карточки
// (громкими остаются только schedule/sub_type-изменения).
func (r *OutageReport) Fingerprint(diff *map[string]any, power mqttclient.Snapshot) string {
	return r.MainText(time.Now().In(kyivTZ), diff, power)
}

// ScheduleFingerprint — каноническая запись РЕАЛЬНОГО расписания групп нашего
// дома: по строке на интервал `ДД.ММ.ГГГГ|группа|старт-конец|статус`.
//
//   - учитываются только сегодняшний и будущие дни;
//   - дни без данных не дают ни одной строки — «пустой завтра» равен «дня нет»;
//   - fact.update, updateTimestamp, sub_type и даты работ сюда не входят.
//
// Строка хранится в state.json как есть (читаемо, удобно для отладки).
func (r *OutageReport) ScheduleFingerprint() string {
	lines := []string{}
	days := append([]Day{}, r.Days...)
	sort.Slice(days, func(i, j int) bool { return days[i].Ts < days[j].Ts })
	for _, day := range days {
		if day.Offset < 0 {
			continue
		}
		for _, g := range day.Groups {
			for _, iv := range g.Summary() {
				lines = append(lines, fmt.Sprintf("%s|%s|%s-%s|%s", day.Date, g.Group, iv.Start, iv.End, iv.Status))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// ScheduleChangedSince — изменилось ли расписание относительно сохранённого
// отпечатка.
//
// Смена суток: в старом отпечатке отбрасываются строки дней, которые уже
// прошли (дата < сегодня по этому отчёту). Иначе вчерашний «сегодня»
// выпал бы из нового отпечатка и дал ложное срабатывание в 00:00.
// Остальные дни сравниваются по абсолютной дате.
func (r *OutageReport) ScheduleChangedSince(previous *string, now time.Time) bool {
	if previous == nil {
		return false // первое получение данных — базовая линия
	}
	kept := []string{}
	for _, line := range strings.Split(*previous, "\n") {
		datePart := line
		if i := strings.IndexByte(line, '|'); i >= 0 {
			datePart = line[:i]
		}
		d, err := time.Parse("02.01.2006", datePart)
		if err != nil {
			kept = append(kept, line)
			continue
		}
		dd := dateOnly{Year: d.Year(), Month: d.Month(), Day: d.Day()}
		if r.TodayDate == nil || !dd.Before(*r.TodayDate) {
			kept = append(kept, line)
		}
	}
	// сравнение — только по будущей части сегодняшних интервалов (см. clipFingerprintToNow);
	// сохраняемые/показываемые отпечатки и тексты сообщений остаются полными
	return clipFingerprintToNow(strings.Join(kept, "\n"), now) !=
		clipFingerprintToNow(r.ScheduleFingerprint(), now)
}

// clipFingerprintToNow — копия отпечатка расписания, где СЕГОДНЯШНИЕ интервалы
// обрезаны слева по now: закончившиеся (end <= now) отбрасываются, у идущих
// start = max(start, now). Другие дни не затрагиваются. Нужна ТОЛЬКО для решения
// «громкое/тихое»: правки, целиком лежащие в прошлом, не должны давать звук.
func clipFingerprintToNow(fp string, now time.Time) string {
	now = now.In(kyivTZ)
	today := now.Format("02.01.2006")
	nowMin := now.Hour()*60 + now.Minute()
	out := []string{}
	for _, line := range strings.Split(fp, "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 4 || parts[0] != today {
			out = append(out, line)
			continue
		}
		rng := strings.SplitN(parts[2], "-", 2)
		if len(rng) != 2 {
			out = append(out, line)
			continue
		}
		start, end := toMinutes(rng[0]), endMinutes(rng[1])
		if end <= nowMin {
			continue
		}
		if start < nowMin {
			start = nowMin
		}
		parts[2] = fmt.Sprintf("%02d:%02d-%s", start/60, start%60, rng[1])
		out = append(out, strings.Join(parts, "|"))
	}
	return strings.Join(out, "\n")
}

// --------------------------------------------------------------------------- //
// Разбор JSON
// --------------------------------------------------------------------------- //

// dict — PHP отдаёт пустой объект как [] — приводим к map.
func asDict(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// clean — непустое значение (не в EMPTY_VALUES) или nil.
func clean(value any) *string {
	if value == nil {
		return nil
	}
	s := strings.TrimSpace(fmt.Sprint(value))
	if emptyValues[s] {
		return nil
	}
	return &s
}

func hourKey(h string) int {
	n, err := strconv.Atoi(h)
	if err != nil {
		return 1000000
	}
	return n
}

// FormatDuration — 30 -> '30 мин', 120 -> '2 ч', 210 -> '3 ч 30 мин'.
func formatDuration(minutes int) string {
	minutes = max(0, minutes)
	hours, rest := minutes/60, minutes%60
	if hours == 0 {
		return fmt.Sprintf("%d мин", rest)
	}
	if rest == 0 {
		return fmt.Sprintf("%d ч", hours)
	}
	return fmt.Sprintf("%d ч %d мин", hours, rest)
}

func toMinutes(hhmm string) int {
	parts := strings.SplitN(hhmm, ":", 2)
	if len(parts) != 2 { // кривые данные ДТЭК/state не должны ронять бота
		return 0
	}
	h, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
	return h*60 + m
}

// endMinutes — минуты КОНЦА интервала: «00:00» в роли конца означает полночь
// (24:00), а не начало суток. Для начала интервала используйте toMinutes.
func endMinutes(hhmm string) int {
	if m := toMinutes(hhmm); m != 0 {
		return m
	}
	return 24 * 60
}

func fromMinutes(total int) string {
	return fmt.Sprintf("%02d:%02d", total/60, total%60)
}

// groupTitle — 'GPV1.1' -> 'Группа 1.1'.
func groupTitle(group string) string {
	m := groupNumRe.FindStringSubmatch(group)
	if m == nil {
		return group
	}
	return "Группа " + m[1]
}

// intervalEndDT — ('20.10.2026', '24:00') или ('20.10.2026', '00:00') -> 21.10.2026 00:00 (Europe/Kyiv).
func intervalEndDT(dateStr, end string) time.Time {
	// полночь именно по Киеву (а не UTC), иначе конец интервала сдвигается на 2–3 ч
	base, _ := time.ParseInLocation("02.01.2006", dateStr, kyivTZ)
	m := endMinutes(end) // «00:00» как конец = полночь следующих суток
	// time.Date (а не Add) — корректно в сутки перехода на летнее/зимнее время
	return time.Date(base.Year(), base.Month(), base.Day(), m/60, m%60, 0, 0, kyivTZ)
}

// redsFromFingerprint — канонический отпечаток
// `ДД.ММ.ГГГГ|группа|старт-конец|статус` -> {дата: {🔴 (старт, конец)}}.
func redsFromFingerprint(fp string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, line := range strings.Split(fp, "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 4 {
			continue
		}
		d, rng, status := parts[0], parts[2], parts[3]
		if _, err := time.Parse("02.01.2006", d); err != nil {
			continue
		}
		reds, ok := out[d]
		if !ok {
			reds = map[string]bool{}
			out[d] = reds
		}
		if status == off && strings.Contains(rng, "-") {
			start, end := splitRange(rng)
			reds[start+"-"+end] = true
		}
	}
	return out
}

// window — окно sub_type -> ('16:25', '17:30'); если время известно не
// полностью — nil.
func window(startDate, endDate *string) [2]string {
	s, e := extractTime(startDate), extractTime(endDate)
	if s == nil || e == nil {
		return [2]string{}
	}
	return [2]string{*s, *e}
}

// parseDateDay — дата ДД.ММ.ГГГГ из строки start_date/end_date; нет даты — nil.
func parseDateDay(value *string) *dateOnly {
	if value == nil {
		return nil
	}
	m := dateRe.FindStringSubmatch(*value)
	if m == nil {
		return nil
	}
	d, err := time.Parse("02.01.2006", m[1])
	if err != nil {
		return nil
	}
	return &dateOnly{Year: d.Year(), Month: d.Month(), Day: d.Day()}
}

// windowSpan — окно sub_type как (день начала, день конца, минуты начала, минуты
// конца). Нет даты начала — берётся today; нет даты конца: конец позже начала —
// тот же день, иначе следующий.
//
// Конец «00:00» трактуется как полночь (24:00) ДНЯ, КОТОРЫЙ ЗАКАНЧИВАЕТСЯ:
// 17:02–00:00 с end_date = завтра -> конец 24:00 сегодня; без даты или с датой
// того же дня -> тоже 24:00 сегодня. Так окно «до полуночи» равно интервалу
// графика «до 24:00». ok=false — времени нет или не от чего считать день.
func windowSpan(startDate, endDate *string, today *dateOnly) (startDay, endDay *dateOnly, s, e int, ok bool) {
	w := window(startDate, endDate)
	if w == [2]string{} {
		return nil, nil, 0, 0, false
	}
	s, e = toMinutes(w[0]), toMinutes(w[1])

	startDay = parseDateDay(startDate)
	if startDay == nil {
		if today == nil {
			return nil, nil, 0, 0, false
		}
		d := *today
		startDay = &d
	}
	endDay = parseDateDay(endDate)

	if e == 0 {
		e = 24 * 60
		if endDay == nil {
			endDay = startDay
		} else if startDay.Before(*endDay) {
			d := addDays(*endDay, -1) // 00:00 завтра = 24:00 сегодня
			endDay = &d
		}
	} else if endDay == nil {
		if e > s {
			endDay = startDay
		} else {
			nd := addDays(*startDay, 1)
			endDay = &nd
		}
	}
	return startDay, endDay, s, e, true
}

// windowEnd — момент окончания окна sub_type (даты нет — сегодня;
// конец раньше начала — завтра; «00:00» как конец — полночь).
func windowEnd(startDate, endDate *string, today dateOnly) *time.Time {
	_, endDay, _, e, ok := windowSpan(startDate, endDate, &today)
	if !ok {
		return nil
	}
	t := time.Date(endDay.Year, endDay.Month, endDay.Day, e/60, e%60, 0, 0, kyivTZ)
	return &t
}

// DiffIsActive — блок «Было/Стало» показывается, пока max(конец изменённых
// интервалов) > now И не сменились календарные сутки (Europe/Kyiv)
// относительно записи. Вчерашний diff не адаптируется — он считается
// устаревшим и должен быть удалён (last_diff = nil).
func DiffIsActive(diff map[string]any, now time.Time) bool {
	secs, ok := diff["sections"].([]map[string]any)
	if !ok || len(secs) == 0 {
		return false
	}
	now = now.In(kyivTZ)
	day, ok := diff["day"].(string)
	if !ok {
		return false
	}
	if _, err := time.Parse("02.01.2006", day); err != nil {
		return false
	}
	untilVal, ok := diff["until"]
	if !ok {
		return false
	}
	var until int64
	switch v := untilVal.(type) {
	case float64:
		until = int64(v)
	case int:
		until = int64(v)
	default:
		return false
	}
	return day == now.Format("02.01.2006") && until > now.Unix()
}

// DropSubTypeSections — убирает из diff секции sub_type (когда блок 📢 пропал или
// сменился без громкого уведомления) и пересчитывает until по оставшимся секциям.
// Секции расписания остаются. Секций не осталось -> nil.
func DropSubTypeSections(diff *map[string]any) *map[string]any {
	if diff == nil {
		return nil
	}
	secs, _ := (*diff)["sections"].([]map[string]any)
	kept := []map[string]any{}
	var maxEnd int64
	for _, sec := range secs {
		if kind, _ := sec["kind"].(string); kind == "sub_type" {
			continue
		}
		kept = append(kept, sec)
		dayStr, _ := sec["date"].(string)
		for _, key := range []string{"before", "after"} {
			ivs, _ := sec[key].([][]string)
			for _, iv := range ivs {
				if e := intervalEndDT(dayStr, iv[1]).Unix(); e > maxEnd {
					maxEnd = e
				}
			}
		}
	}
	if len(kept) == len(secs) {
		return diff // sub_type-секций не было — ничего не меняем
	}
	if len(kept) == 0 {
		return nil
	}
	res := make(map[string]any, len(*diff))
	for k, v := range *diff {
		res[k] = v
	}
	res["sections"] = kept
	res["until"] = int(maxEnd)
	return &res
}

// ParseDiff — проверяет и нормализует `last_diff` из state.json;
// битая структура -> nil.
func ParseDiff(raw any) *map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	untilF, ok := m["until"].(float64)
	if !ok {
		return nil
	}
	day, ok := m["day"].(string)
	if !ok {
		return nil
	}
	if _, err := time.Parse("02.01.2006", day); err != nil {
		return nil
	}
	secsRaw, ok := m["sections"].([]any)
	if !ok {
		return nil
	}
	sections := []map[string]any{}
	for _, secRaw := range secsRaw {
		sec, ok := secRaw.(map[string]any)
		if !ok {
			return nil
		}
		kind, ok := sec["kind"].(string)
		if !ok || (kind != "schedule" && kind != "sub_type") {
			continue
		}
		item := map[string]any{"kind": kind}
		before := [][]string{}
		if b, ok := sec["before"].([]any); ok {
			for _, x := range b {
				pair, ok := x.([]any)
				if !ok || len(pair) != 2 {
					return nil
				}
				s, ok1 := pair[0].(string)
				e, ok2 := pair[1].(string)
				if !ok1 || !ok2 {
					return nil
				}
				before = append(before, []string{s, e})
			}
		}
		after := [][]string{}
		if a, ok := sec["after"].([]any); ok {
			for _, x := range a {
				pair, ok := x.([]any)
				if !ok || len(pair) != 2 {
					return nil
				}
				s, ok1 := pair[0].(string)
				e, ok2 := pair[1].(string)
				if !ok1 || !ok2 {
					return nil
				}
				after = append(after, []string{s, e})
			}
		}
		item["before"] = before
		item["after"] = after
		if kind == "schedule" {
			date, ok := sec["date"].(string)
			if !ok {
				return nil
			}
			if _, err := time.Parse("02.01.2006", date); err != nil {
				return nil
			}
			item["date"] = date
		} else {
			title, ok := sec["title"].(string)
			if !ok {
				return nil
			}
			item["title"] = title
		}
		sections = append(sections, item)
	}
	if len(sections) == 0 {
		return nil
	}
	res := map[string]any{"day": day, "until": int(untilF), "sections": sections}
	// сохраняем fact_update (момент изменения графика), если есть
	if fu, ok := m["fact_update"].(string); ok && fu != "" {
		res["fact_update"] = fu
	}
	if da, ok := m["detected_at"].(string); ok && da != "" {
		res["detected_at"] = da
	}
	return &res
}

// hourSlots — один часовой слот ДТЭК -> 1–2 интервала (статусы
// «первые/вторые 30 минут»).
func hourSlots(start, end, code string) []Interval {
	halves, ok := statusHalves[code]
	if !ok {
		halves = [2]string{unknown, unknown}
	}
	first, second := halves[0], halves[1]
	if first == second {
		return []Interval{{start, end, first}}
	}
	mid := fromMinutes(toMinutes(start) + 30)
	return []Interval{{start, mid, first}, {mid, end, second}}
}

// buildHours — {'1': 'yes', ...} -> список получасовых/часовых слотов.
func buildHours(hoursRaw map[string]any, timeZone map[string]any) []Interval {
	// сортировка по числовому ключу часа (не лексикографическая)
	keys := []string{}
	for h := range hoursRaw {
		keys = append(keys, h)
	}
	sort.SliceStable(keys, func(i, j int) bool { return hourKey(keys[i]) < hourKey(keys[j]) })
	hours := []Interval{}
	for _, hour := range keys {
		start, end := hourRange(hour, timeZone)
		codeStr, _ := hoursRaw[hour].(string)
		hours = append(hours, hourSlots(start, end, codeStr)...)
	}
	return hours
}

// hourRange — время начала/окончания часа по preset.time_zone.
func hourRange(hour string, timeZone map[string]any) (string, string) {
	if tz, ok := timeZone[hour]; ok {
		if list, ok := tz.([]any); ok && len(list) >= 3 {
			s, _ := list[1].(string)
			e, _ := list[2].(string)
			return s, e
		}
	}
	h, err := strconv.Atoi(hour)
	if err != nil {
		h = 1
	}
	h -= 1
	return fmt.Sprintf("%02d:00", h), fmt.Sprintf("%02d:00", h+1)
}

var (
	tsTimeFirstRe = regexp.MustCompile(`(\d{1,2}):(\d{2})\s+(\d{1,2})\.(\d{1,2})\.(\d{4})`)
	tsDateFirstRe = regexp.MustCompile(`(\d{1,2})\.(\d{1,2})\.(\d{4})\s+(\d{1,2}):(\d{2})`)
	timeRe        = regexp.MustCompile(`(\d{1,2}):(\d{2})`)
	dateRe        = regexp.MustCompile(`(\d{2}\.\d{2}\.\d{4})`)
	groupNumRe    = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*$`)
)

// FormatTimestamp — приводит 'ЧЧ:ММ ДД.ММ.ГГГГ' и 'ДД.ММ.ГГГГ ЧЧ:ММ'
// к виду 'ДД.ММ.ГГГГ ЧЧ:ММ'.
func formatTimestamp(value any) string {
	s := strings.TrimSpace(fmt.Sprint(value))
	if s == "" {
		return "—"
	}
	var hh, mm, d, mo, y string
	if m := tsTimeFirstRe.FindStringSubmatch(s); m != nil {
		hh, mm, d, mo, y = m[1], m[2], m[3], m[4], m[5]
	} else if m := tsDateFirstRe.FindStringSubmatch(s); m != nil {
		d, mo, y, hh, mm = m[1], m[2], m[3], m[4], m[5]
	} else {
		return s // неизвестный формат — показываем как есть
	}
	di, _ := strconv.Atoi(d)
	moI, _ := strconv.Atoi(mo)
	hhI, _ := strconv.Atoi(hh)
	return fmt.Sprintf("%02d.%02d.%s %02d:%s", di, moI, y, hhI, mm)
}

// ExtractTime — '02.10.2026 16:25' / '16:25 02.10.2026' / '16:25' -> '16:25';
// нет времени -> nil.
func extractTime(value *string) *string {
	if value == nil {
		return nil
	}
	m := timeRe.FindStringSubmatch(*value)
	if m == nil {
		return nil
	}
	h, _ := strconv.Atoi(m[1])
	s := fmt.Sprintf("%02d:%s", h, m[2])
	return &s
}

// cleanTimestamp — как clean(), но непустое значение приводится к
// 'ДД.ММ.ГГГГ ЧЧ:ММ'.
func cleanTimestamp(value any) *string {
	s := clean(value)
	if s == nil {
		return nil
	}
	t := formatTimestamp(*s)
	return &t
}

// ParseReport — разбор JSON-ответа ДТЭК в OutageReport.
func ParseReport(result map[string]any, house string) (*OutageReport, error) {
	if v, ok := result["result"]; ok && v == false {
		return nil, &DtekError{"ДТЭК вернул result=false"}
	}

	preset := asDict(result["preset"])
	timeZone := asDict(preset["time_zone"])

	houses := asDict(result["data"])
	infoRaw, ok := houses[house]
	info, ok := infoRaw.(map[string]any)
	if !ok {
		keys := []string{}
		for k := range houses {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 15 {
			keys = keys[:15]
		}
		return nil, dtekErrorf("Дом %q не найден в ответе (ключи: %s)", house, strings.Join(keys, ", "))
	}

	groupsRaw := info["sub_type_reason"]
	var groups []string
	switch v := groupsRaw.(type) {
	case string:
		groups = []string{v}
	case []any:
		for _, g := range v {
			groups = append(groups, fmt.Sprint(g))
		}
	}

	fact := asDict(result["fact"])
	factData := asDict(fact["data"])

	var todayDate time.Time
	if v, ok := fact["today"].(float64); ok && v > 0 {
		todayDate = time.Unix(int64(v), 0).In(kyivTZ)
		todayDate = time.Date(todayDate.Year(), todayDate.Month(), todayDate.Day(), 0, 0, 0, 0, kyivTZ)
	} else {
		now := time.Now().In(kyivTZ)
		todayDate = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, kyivTZ)
	}

	days := []Day{}
	var tsKeys []string
	for ts := range factData {
		tsKeys = append(tsKeys, ts)
	}
	sort.Slice(tsKeys, func(i, j int) bool {
		a, _ := strconv.Atoi(tsKeys[i])
		b, _ := strconv.Atoi(tsKeys[j])
		return a < b
	})
	for _, ts := range tsKeys {
		tsInt, _ := strconv.ParseInt(ts, 10, 64)
		dt := time.Unix(tsInt, 0).In(kyivTZ)
		day := Day{
			Ts:      tsInt,
			Date:    dt.Format("02.01.2006"),
			Weekday: weekdaysRU[(int(dt.Weekday())+6)%7],
			IsToday: sameDay(dateOnlyOf(dt), dateOnlyOf(todayDate)),
			Offset:  daysBetween(dateOnlyOf(todayDate), dateOnlyOf(dt)),
		}
		dayGroups := asDict(factData[ts])
		for _, g := range groups {
			hours := buildHours(asDict(dayGroups[g]), timeZone)
			day.Groups = append(day.Groups, GroupDay{g, groupTitle(g), hours})
		}
		days = append(days, day)
	}

	todayOnly := dateOnlyOf(todayDate)
	return &OutageReport{
		House:           house,
		UpdateTimestamp: formatTimestamp(result["updateTimestamp"]),
		SubType:         clean(info["sub_type"]),
		StartDate:       cleanTimestamp(info["start_date"]),
		EndDate:         cleanTimestamp(info["end_date"]),
		Groups:          groups,
		FactUpdate:      formatTimestamp(fact["update"]),
		Days:            days,
		TodayDate:       &todayOnly,
	}, nil
}

// --------------------------------------------------------------------------- //
// Клиент
// --------------------------------------------------------------------------- //

// DtekClient — держит одну сессию (cookies) и кэширует CSRF-токен между
// запросами. Сетевые запросы идут через enetx/surf с подражанием Chrome —
// сайт за Incapsula, обычный http.Client получает JS-челлендж без CSRF-тега.
type DtekClient struct {
	Street  string
	House   string
	Timeout time.Duration

	client *surf.Client
	csrf   string
	mu     sync.Mutex
}

var dtekUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"

var dtekBaseHeaders = map[string]string{
	"Accept":           "application/json, text/javascript, */*; q=0.01",
	"Accept-Language":  "ru-UA,ru;q=0.9,en-UA;q=0.8,en;q=0.7",
	"Content-Type":     "application/x-www-form-urlencoded; charset=UTF-8",
	"X-Requested-With": "XMLHttpRequest",
	"Origin":           baseURL,
	"Referer":          mainPageURL,
}

// RefreshToken — загрузка главной страницы для получения Cookies и CSRF-токена.
func (c *DtekClient) RefreshToken() error {
	resp := c.client.Get(mainPageURL).
		SetHeaders(dtekBaseHeaders).
		SetHeaders("User-Agent", dtekUserAgent).
		Do()
	if resp.IsErr() {
		return dtekErrorf("ошибка запроса: %w", resp.Err())
	}
	body := resp.Ok().Body.String().Unwrap().Std()
	token := extractCSRFToken(body)
	if token == "" {
		// статус, размер и признак антибота — чтобы по логу было видно причину
		return dtekErrorf("%w (HTTP %d, %d байт, Incapsula: %t)",
			&DtekError{"Не удалось получить CSRF-токен"},
			resp.Ok().StatusCode, len(body), strings.Contains(body, "Incapsula"))
	}
	c.mu.Lock()
	c.csrf = token
	c.mu.Unlock()
	return nil
}

func (c *DtekClient) post() (map[string]any, error) {
	now := time.Now().In(kyivTZ).Format("02.01.2006 15:04")
	// Порядок полей важен для сервера — используем упорядоченную карту.
	form := g.NewMapOrd[string, string]()
	form.Insert("method", "getHomeNum")
	form.Insert("update", now)
	form.Insert("data[0][name]", "street")
	form.Insert("data[0][value]", c.Street)
	form.Insert("data[1][name]", "house_num")
	form.Insert("data[1][value]", c.House)
	form.Insert("data[2][name]", "updateFact")
	form.Insert("data[2][value]", now)

	resp := c.client.Post(dtekAjaxURL).
		SetHeaders(dtekBaseHeaders).
		SetHeaders("User-Agent", dtekUserAgent).
		AddHeaders("X-CSRF-Token", c.csrf).
		Body(form).
		Do()
	if resp.IsErr() {
		return nil, dtekErrorf("ошибка запроса: %w", resp.Err())
	}
	r := resp.Ok()
	if r.StatusCode != 200 {
		text := r.Body.String().Unwrap().Std()
		if len(text) > 200 {
			text = text[:200]
		}
		return nil, dtekErrorf("HTTP %d: %s", r.StatusCode, text)
	}
	var data map[string]any
	if err := r.Body.JSON(&data); err != nil {
		return nil, dtekErrorf("не удалось разобрать JSON: %w", err)
	}
	return data, nil
}

// FetchRaw — один запрос; при сбое токена/сессии — один повтор с новым токеном.
func (c *DtekClient) FetchRaw() (map[string]any, error) {
	c.mu.Lock()
	hasToken := c.csrf != ""
	c.mu.Unlock()
	if !hasToken {
		if err := c.RefreshToken(); err != nil {
			c.Close() // не тащим cookies неудачной попытки в следующий опрос
			return nil, err
		}
	}
	data, err := c.post()
	if err != nil {
		// токен мог протухнуть, сессия — сломаться: пересоздаём и повторяем
		c.Close()
		if err := c.RefreshToken(); err != nil {
			c.Close()
			return nil, err
		}
		return c.post()
	}
	return data, nil
}

// FetchReport — запрос и разбор в OutageReport.
func (c *DtekClient) FetchReport() (*OutageReport, error) {
	raw, err := c.FetchRaw()
	if err != nil {
		return nil, err
	}
	return ParseReport(raw, c.House)
}

// Close — сброс сессии (cookies + CSRF-токен). Пересоздаёт клиент с
// чистым cookie-jar: FetchRaw сразу после Close() вызывает RefreshToken.
func (c *DtekClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		c.client.Close()
	}
	c.client = newSurfClient(c.Timeout)
	c.csrf = ""
}

func newSurfClient(timeout time.Duration) *surf.Client {
	return surf.NewClient().
		Builder().
		Impersonate().Windows().Chrome().
		Session().
		Timeout(timeout).
		Build().
		Unwrap()
}

// NewDtekClient — создаёт клиент с подражанием Chrome и собственным
// cookie-jar (аналог curl_cffi AsyncSession с impersonate="chrome124").
//
// street и house обязательны (в main задаются через DTEK_STREET / DTEK_HOUSE).
func NewDtekClient(street, house string, timeout time.Duration) *DtekClient {
	return &DtekClient{
		Street:  street,
		House:   house,
		Timeout: timeout,
		client:  newSurfClient(timeout),
	}
}

// --------------------------------------------------------------------------- //
// Вспомогательные
// --------------------------------------------------------------------------- //

// extractCSRFToken ищет <meta name="csrf-token"> независимо от порядка атрибутов.
func extractCSRFToken(html string) string {
	tagRe := regexp.MustCompile(`(?s)<meta\b[^>]*?>`)
	contentRe := regexp.MustCompile(`(?i)content\s*=\s*"([^"]*)"`)
	for _, tag := range tagRe.FindAllString(html, -1) {
		if strings.Contains(strings.ToLower(tag), `name="csrf-token"`) {
			if m := contentRe.FindStringSubmatch(tag); len(m) > 1 {
				return m[1]
			}
		}
	}
	return ""
}

func sameDay(a, b dateOnly) bool {
	return a == b
}

func addDays(d dateOnly, n int) dateOnly {
	return dateOnlyOf(d.Time().AddDate(0, 0, n))
}

func daysBetween(a, b dateOnly) int {
	au := time.Date(a.Year, a.Month, a.Day, 0, 0, 0, 0, time.UTC)
	bu := time.Date(b.Year, b.Month, b.Day, 0, 0, 0, 0, time.UTC)
	return int(bu.Sub(au).Hours() / 24)
}

func splitRange(rng string) (string, string) {
	parts := strings.SplitN(rng, "-", 2)
	if len(parts) != 2 {
		return parts[0], ""
	}
	return parts[0], parts[1]
}

func samePair(a, b [2]string) bool {
	return a[0] == b[0] && a[1] == b[1]
}

func pairs(keys []string) [][]string {
	out := make([][]string, 0, len(keys))
	for _, k := range keys {
		s, e := splitRange(k)
		out = append(out, []string{s, e})
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	keys := []string{}
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
