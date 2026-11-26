package mqttclient

import (
	"strconv"
	"time"
)

// FormatBlock — строки блока «Сейчас» (с завершающей пустой строкой).
// Для StateUnknown возвращает nil: блок скрыт.
//
// Время смены показывается как «ЧЧ:ММ», если оно в те же сутки, что и now
// (в часовом поясе loc), и как «ДД.ММ.ГГГГ ЧЧ:ММ», если сутки уже сменились.
func FormatBlock(s Snapshot, loc *time.Location, now time.Time) []string {
	var icon string
	switch s.State {
	case StateOnline:
		icon = "🟢"
	case StateNoPower:
		icon = "🔴"
	default:
		return nil
	}
	if loc == nil {
		loc = time.Local
	}
	since := s.Since.In(loc)
	layout := "15:04"
	y1, m1, d1 := since.Date()
	y2, m2, d2 := now.In(loc).Date()
	if y1 != y2 || m1 != m2 || d1 != d2 {
		layout = "02.01.2006 15:04"
	}
	line := icon + " " + since.Format(layout)
	if s.State == StateOnline && s.Voltage != nil {
		line += " · ⚡️ " + strconv.FormatFloat(*s.Voltage, 'f', 1, 64) + " V"
	}
	return []string{"Сейчас:", line, ""}
}
