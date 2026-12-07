package mqttclient

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newTest() (*Machine, *clock) {
	c := &clock{t: time.Date(2026, 11, 14, 6, 0, 0, 0, time.UTC)}
	return NewMachine(150*time.Second, 50*time.Second, c.now), c
}

func volt(v float64) *float64 { return &v }

func TestOnlineThenNoPowerThenOnline(t *testing.T) {
	m, c := newTest()
	t0 := c.t
	m.Message(Payload{Online: true, Voltage: volt(229.5)}, false)
	s := m.Snapshot()
	if s.State != StateOnline || !s.Since.Equal(t0) || s.Voltage == nil || *s.Voltage != 229.5 {
		t.Fatalf("online: %+v", s)
	}

	c.add(60 * time.Second)
	m.Message(Payload{Online: true, Voltage: volt(230.1)}, false)
	s = m.Snapshot()
	if !s.Since.Equal(t0) || *s.Voltage != 230.1 {
		t.Fatalf("heartbeat не должен менять since: %+v", s)
	}

	// первое false: ещё не подтверждено, держим online
	c.add(60 * time.Second)
	tFalse := c.t
	m.Message(Payload{Online: false}, false)
	if s = m.Snapshot(); s.State != StateOnline {
		t.Fatalf("до подтверждения ждём online: %+v", s)
	}
	// второе false: подтверждено, время — от первого
	c.add(60 * time.Second)
	m.Message(Payload{Online: false}, false)
	s = m.Snapshot()
	if s.State != StateNoPower || !s.Since.Equal(tFalse) || s.Voltage != nil {
		t.Fatalf("no_power: %+v", s)
	}
	// дальнейшие false — heartbeat
	c.add(60 * time.Second)
	m.Message(Payload{Online: false}, false)
	if s = m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tFalse) {
		t.Fatalf("no_power heartbeat: %+v", s)
	}
	// свет вернулся
	c.add(60 * time.Second)
	tBack := c.t
	m.Message(Payload{Online: true, Voltage: volt(228)}, false)
	if s = m.Snapshot(); s.State != StateOnline || !s.Since.Equal(tBack) {
		t.Fatalf("online после no_power: %+v", s)
	}
}

func TestRouterDownByLWTAndSilence(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(30 * time.Second)
	m.Message(Payload{Online: false}, false) // LWT
	c.add(140 * time.Second)
	if s := m.Snapshot(); s.State != StateOnline {
		t.Fatalf("внутри окна подтверждения держим online: %+v", s)
	}
	c.add(20 * time.Second) // 160 с после LWT
	if s := m.Snapshot(); s.State != StateUnknown {
		t.Fatalf("router_down: блок скрыт, got %+v", s)
	}
	if FormatBlock(m.Snapshot(), time.UTC, c.t) != nil {
		t.Fatal("блок должен быть скрыт")
	}
	// роутер вернулся: время смены — момент возврата, а не старое
	tBack := c.t.Add(30 * time.Second)
	c.t = tBack
	m.Message(Payload{Online: true, Voltage: volt(227)}, false)
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(tBack) {
		t.Fatalf("после router_down since=момент возврата: %+v", s)
	}
}

func TestShortRouterBlipKeepsSince(t *testing.T) {
	m, c := newTest()
	t0 := c.t
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(10 * time.Second)
	m.Message(Payload{Online: false}, false) // LWT
	c.add(30 * time.Second)
	m.Message(Payload{Online: true, Voltage: volt(229)}, false) // агент вернулся
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(t0) {
		t.Fatalf("blip не должен менять since: %+v", s)
	}
}

func TestRetainedRedeliveryNoChange(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(60 * time.Second)
	tFalse := c.t
	m.Message(Payload{Online: false}, false)
	c.add(60 * time.Second)
	m.Message(Payload{Online: false}, false) // no_power подтверждён
	// реконнект бота + retained false: since не меняется
	c.add(10 * time.Second)
	m.Connected()
	m.Message(Payload{Online: false}, true)
	if s := m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tFalse) {
		t.Fatalf("retained не должен сбрасывать since: %+v", s)
	}
}

func TestRetainedFalseDoesNotRefreshFreshness(t *testing.T) {
	m, c := newTest()
	m.Restore(StateNoPower, c.t.Add(-time.Hour))
	m.Connected()
	m.Message(Payload{Online: false}, true) // retained LWT, агент на деле мёртв
	c.add(151 * time.Second)
	if s := m.Snapshot(); s.State != StateUnknown {
		t.Fatalf("агент молчит -> router_down: %+v", s)
	}
}

func TestRestoreKeepsSinceOnSameRetained(t *testing.T) {
	m, c := newTest()
	since := c.t.Add(-3 * time.Hour)
	m.Restore(StateOnline, since)
	m.Connected()
	m.Message(Payload{Online: true, Voltage: volt(228.4)}, true)
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(since) {
		t.Fatalf("restore+retained: %+v", s)
	}
}

func TestRestoreThenRetainedFalseThenLive(t *testing.T) {
	m, c := newTest()
	m.Restore(StateOnline, c.t.Add(-3*time.Hour))
	m.Connected()
	tStart := c.t
	m.Message(Payload{Online: false}, true) // retained: пока не подтверждено
	if s := m.Snapshot(); s.State != StateOnline {
		t.Fatalf("держим online: %+v", s)
	}
	c.add(55 * time.Second)
	m.Message(Payload{Online: false}, false)
	if s := m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tStart) {
		t.Fatalf("no_power с момента фиксации: %+v", s)
	}
}

func TestNoDataIsUnknownAndBotBlip(t *testing.T) {
	m, c := newTest()
	if m.Snapshot().State != StateUnknown {
		t.Fatal("без данных — Unknown")
	}
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	t0 := c.t
	// короткий обрыв самого бота: состояние не меняется
	c.add(100 * time.Second)
	m.Connected()
	c.add(60 * time.Second)
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(t0) {
		t.Fatalf("blip бота: %+v", s)
	}
	// долгое молчание
	c.add(200 * time.Second)
	if m.Snapshot().State != StateUnknown {
		t.Fatal("долгое молчание -> Unknown")
	}
}

func TestPersisted(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true}, false)
	s, since := m.Persisted()
	if s != StateOnline || !since.Equal(c.t) {
		t.Fatalf("persisted: %v %v", s, since)
	}
	if ParseState(s.String()) != StateOnline || ParseState("мусор") != StateUnknown {
		t.Fatal("ParseState")
	}
}

func TestFormatBlock(t *testing.T) {
	loc := time.FixedZone("x", 2*3600)
	since := time.Date(2026, 11, 14, 4, 25, 0, 0, time.UTC) // 06:25 в x
	now := since.Add(time.Hour)
	got := FormatBlock(Snapshot{State: StateOnline, Since: since, Voltage: volt(229.5)}, loc, now)
	want := []string{"Сейчас:", "🟢 06:25 · ⚡️ 229.5 V", ""}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	got = FormatBlock(Snapshot{State: StateOnline, Since: since}, loc, now) // без напряжения
	if len(got) != 3 || got[1] != "🟢 06:25" || got[2] != "" {
		t.Fatalf("без voltage: %q", got)
	}
	got = FormatBlock(Snapshot{State: StateNoPower, Since: since}, loc, now)
	if len(got) != 3 || got[0] != "Сейчас:" || got[1] != "🔴 06:25" || got[2] != "" {
		t.Fatalf("no_power: %q", got)
	}
	if FormatBlock(Snapshot{}, loc, now) != nil {
		t.Fatal("Unknown -> nil")
	}

	// сутки сменились (в часовом поясе loc), время осталось прежним -> с датой
	nextDay := since.Add(24 * time.Hour)
	got = FormatBlock(Snapshot{State: StateOnline, Since: since, Voltage: volt(229.5)}, loc, nextDay)
	if len(got) != 3 || got[1] != "🟢 14.11.2026 06:25 · ⚡️ 229.5 V" {
		t.Fatalf("с датой: %q", got)
	}
	// граница суток считается по loc, а не по UTC: 23:30 и 00:10 по loc — разные сутки
	late := time.Date(2026, 11, 14, 21, 30, 0, 0, time.UTC) // 23:30 в x (UTC+2)
	got = FormatBlock(Snapshot{State: StateNoPower, Since: late}, loc, late.Add(40*time.Minute))
	if len(got) != 3 || got[1] != "🔴 14.11.2026 23:30" {
		t.Fatalf("граница суток: %q", got)
	}
}

func TestLWTMarkerHidesInstantlyAndShortBlipKeepsSince(t *testing.T) {
	m, c := newTest()
	t0 := c.t
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(20 * time.Second)
	m.Message(Payload{Online: false, LWT: true}, false) // агент умер
	s := m.Snapshot()
	if s.State != StateUnknown || s.Voltage != nil || FormatBlock(s, time.UTC, c.t) != nil {
		t.Fatalf("lwt -> блок скрыт сразу (без ожидания окна): %+v", s)
	}
	// агент вернулся быстро (рестарт): время смены сохраняется
	c.add(40 * time.Second)
	m.Message(Payload{Online: true, Voltage: volt(228)}, false)
	if s = m.Snapshot(); s.State != StateOnline || !s.Since.Equal(t0) {
		t.Fatalf("короткий сбой агента не меняет since: %+v", s)
	}
}

func TestLWTLongDownResetsSince(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(20 * time.Second)
	m.Message(Payload{Online: false, LWT: true}, false)
	c.add(151 * time.Second) // дольше staleAfter
	if m.Snapshot().State != StateUnknown {
		t.Fatal("блок скрыт")
	}
	c.add(10 * time.Second)
	tBack := c.t
	m.Message(Payload{Online: true, Voltage: volt(228)}, false)
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(tBack) {
		t.Fatalf("после долгого молчания since=момент возврата: %+v", s)
	}
}

func TestLWTThenFalseNeedsConfirmation(t *testing.T) {
	// после lwt агент поднялся, розетка не отвечает: LWT не считается «первым false»
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	m.Message(Payload{Online: false, LWT: true}, false)
	c.add(5 * time.Second)
	tFirst := c.t
	m.Message(Payload{Online: false}, false) // первое false
	if s := m.Snapshot(); s.State != StateOnline {
		t.Fatalf("первое false ещё не подтверждено (держим прежнее): %+v", s)
	}
	c.add(60 * time.Second)
	m.Message(Payload{Online: false}, false) // второе false
	if s := m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tFirst) {
		t.Fatalf("второе false -> no_power с момента первого: %+v", s)
	}
}

func TestRetainedLWTAtBotStart(t *testing.T) {
	m, c := newTest()
	since := c.t.Add(-2 * time.Hour)
	m.Restore(StateOnline, since) // бот был остановлен, пока роутер упал
	m.Connected()
	m.Message(Payload{Online: false, LWT: true}, true) // retained-LWT
	if s := m.Snapshot(); s.State != StateUnknown {
		t.Fatalf("retained-LWT при старте -> блок скрыт: %+v", s)
	}
	// переподписка (реконнект) доставляет тот же retained-LWT: ничего не ломается
	c.add(30 * time.Second)
	m.Connected()
	m.Message(Payload{Online: false, LWT: true}, true)
	if m.Snapshot().State != StateUnknown {
		t.Fatal("всё ещё скрыт")
	}
	// агент вернулся быстро — since сохранён
	c.add(30 * time.Second)
	m.Message(Payload{Online: true}, false)
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(since) {
		t.Fatalf("since сохранён после возврата: %+v", s)
	}
}

func TestFlakyFalsesAt30sIntervalDoNotFlip(t *testing.T) {
	// агент шлёт раз в 30 с; единичный сбой розетки даёт 1–2 false подряд — это не no_power
	m, c := newTest()
	t0 := c.t
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	for i := 0; i < 3; i++ { // три серии «false, false, true»
		c.add(30 * time.Second)
		m.Message(Payload{Online: false}, false)
		c.add(30 * time.Second)
		m.Message(Payload{Online: false}, false) // 30 с от первого false < confirmAfter
		if s := m.Snapshot(); s.State != StateOnline {
			t.Fatalf("серия %d: два false с интервалом 30 с не должны давать 🔴: %+v", i, s)
		}
		c.add(30 * time.Second)
		m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	}
	if s := m.Snapshot(); s.State != StateOnline || !s.Since.Equal(t0) {
		t.Fatalf("since не должен меняться: %+v", s)
	}
}

func TestNoPowerConfirmedAfterWindowAt30sInterval(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(30 * time.Second)
	tFirst := c.t
	m.Message(Payload{Online: false}, false) // t+0
	c.add(30 * time.Second)
	m.Message(Payload{Online: false}, false) // t+30: ещё рано
	if m.Snapshot().State != StateOnline {
		t.Fatal("на 30-й секунде ещё не подтверждено")
	}
	c.add(30 * time.Second)
	m.Message(Payload{Online: false}, false) // t+60 >= 50: подтверждено
	if s := m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tFirst) {
		t.Fatalf("после окна подтверждения: %+v", s)
	}
}

func TestConfirmWindowAt60sIntervalStillTwoMessages(t *testing.T) {
	m, c := newTest()
	m.Message(Payload{Online: true, Voltage: volt(229)}, false)
	c.add(60 * time.Second)
	tFirst := c.t
	m.Message(Payload{Online: false}, false)
	c.add(60 * time.Second)
	m.Message(Payload{Online: false}, false) // 60 с >= 50
	if s := m.Snapshot(); s.State != StateNoPower || !s.Since.Equal(tFirst) {
		t.Fatalf("при периоде 60 с достаточно двух сообщений: %+v", s)
	}
}
