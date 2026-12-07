// Package mqttclient — подписчик на MQTT-статус розетки (агент rgb-ic-go) и
// state-машина «есть ли свет».
//
// Агент шлёт {"online":true,"voltage":N} / {"online":false} каждые 60 с, а при
// своей смерти брокер публикует LWT {"online":false,"lwt":true}:
//
//   - lwt:true — агент/роутер недоступны (router_down): блок в боте скрывается
//     сразу, без таймеров. Время смены при этом помнится: если агент вернулся
//     быстро (короткий сбой, рестарт), «🟢 06:25» не сбрасывается, а если молчал
//     дольше staleAfter — начинается новый отсчёт;
//   - online:false без lwt — агент жив, розетка не отвечает. Подтверждается
//     (no_power), только когда false держится без перерыва не меньше
//     confirmAfter (по умолчанию 50 с; при периоде агента 60 с это 2 сообщения,
//     при 30 с — 3): кратковременные сбои опроса розетки не должны давать ложное 🔴.
//     Любое online:true в это окно сбрасывает ожидание;
//   - страховка для старого агента (LWT без поля lwt — неотличим от обычного
//     false) и «тихо зависшего» канала: если дольше staleAfter (по умолчанию
//     150 с) нет ни одного сообщения от агента — состояние Unknown.
//
// Здесь нет зависимости от paho — машина тестируется с подставляемыми часами.
package mqttclient

import (
	"sync"
	"time"
)

// State — подтверждённое состояние электричества.
type State int

const (
	StateUnknown State = iota // нет данных / MQTT выключен / роутер недоступен
	StateOnline               // розетка отвечает (свет есть)
	StateNoPower              // агент жив, розетка не отвечает
)

func (s State) String() string {
	switch s {
	case StateOnline:
		return "online"
	case StateNoPower:
		return "no_power"
	}
	return "unknown"
}

// ParseState — обратное преобразование для state.json (неизвестное -> StateUnknown).
func ParseState(s string) State {
	switch s {
	case "online":
		return StateOnline
	case "no_power":
		return StateNoPower
	}
	return StateUnknown
}

// Payload — контракт данных агента (MQTT-пейлоад).
type Payload struct {
	Online  bool     `json:"online"`
	Voltage *float64 `json:"voltage,omitempty"` // В
	LWT     bool     `json:"lwt,omitempty"`     // только в Last Will: агент мёртв
}

// Snapshot — то, что нужно для отрисовки. State == StateUnknown — блок скрыт.
type Snapshot struct {
	State   State
	Since   time.Time // момент смены состояния (фиксации ботом)
	Voltage *float64  // только для StateOnline
}

// DefaultStaleAfter — два цикла агента (2×60 с) плюс запас.
const DefaultStaleAfter = 150 * time.Second

// DefaultConfirmAfter — сколько должно непрерывно идти online:false, чтобы это
// считалось «розетка без питания». Не привязано к периоду агента: покрывает
// и 60 с (2 сообщения), и 30 с (3 сообщения).
const DefaultConfirmAfter = 50 * time.Second

// Machine — потокобезопасная state-машина.
type Machine struct {
	mu           sync.Mutex
	now          func() time.Time
	staleAfter   time.Duration
	confirmAfter time.Duration

	committed State
	since     time.Time
	voltage   *float64

	pending   bool      // получили online:false, ждём подтверждения
	pendingAt time.Time // момент первого online:false (станет since при подтверждении)

	agentDown bool      // получен LWT: агент мёртв, блок скрыт
	downAt    time.Time // момент получения LWT

	fresh       time.Time // последнее сообщение, доказывающее, что агент жив
	connectedAt time.Time // последний (ре)коннект бота к брокеру
}

// NewMachine создаёт машину; now == nil -> time.Now.
func NewMachine(staleAfter, confirmAfter time.Duration, now func() time.Time) *Machine {
	if now == nil {
		now = time.Now
	}
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	if confirmAfter <= 0 {
		confirmAfter = DefaultConfirmAfter
	}
	m := &Machine{now: now, staleAfter: staleAfter, confirmAfter: confirmAfter}
	m.connectedAt = now()
	return m
}

// Restore — восстановить подтверждённое состояние из state.json (до старта клиента):
// время смены не теряется при рестарте бота, а retained-сообщение его не несёт.
func (m *Machine) Restore(s State, since time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s == StateUnknown || since.IsZero() {
		return
	}
	m.committed = s
	m.since = since
	m.connectedAt = m.now()
}

// reference — от какого момента считается «свежесть».
func (m *Machine) reference() time.Time {
	ref := m.connectedAt
	if m.fresh.After(ref) {
		ref = m.fresh
	}
	if m.downAt.After(ref) {
		ref = m.downAt
	}
	return ref
}

// expire: агент молчит дольше staleAfter -> состояние неизвестно (router_down).
// После этого первое же сообщение начинает новый отсчёт времени смены.
// Вызывается под m.mu.
func (m *Machine) expire(now time.Time) {
	if m.committed == StateUnknown && !m.pending {
		return
	}
	if now.Sub(m.reference()) > m.staleAfter {
		m.committed = StateUnknown
		m.since = time.Time{}
		m.voltage = nil
		m.pending = false
	}
}

// Connected — вызывается при каждом (ре)коннекте бота к брокеру. Короткий обрыв
// (< staleAfter) не меняет состояние; после реконнекта «свежесть» считается заново.
func (m *Machine) Connected() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	m.connectedAt = now
}

// Message — сообщение агента или LWT. retained == true — доставка retained-копии
// при (пере)подписке: она не доказывает, что агент жив сейчас (кроме online:true —
// иначе брокер уже заменил бы его на LWT), и не подтверждает online:false.
func (m *Machine) Message(p Payload, retained bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)

	if p.LWT {
		// агент мёртв (в том числе retained-LWT при старте бота): блок скрываем сразу,
		// но committed/since помним до staleAfter — см. expire.
		m.agentDown = true
		m.downAt = now
		m.pending = false
		return
	}
	m.agentDown = false // любое не-LWT сообщение: агент снова жив

	if p.Online {
		m.fresh = now
		m.pending = false
		if m.committed != StateOnline {
			m.committed = StateOnline
			m.since = now
		}
		m.voltage = p.Voltage
		return
	}

	if !retained {
		m.fresh = now
	}
	switch {
	case m.committed == StateNoPower:
		m.pending = false // уже подтверждено — обычный heartbeat
	case !m.pending:
		m.pending = true
		m.pendingAt = now
	case !retained && now.Sub(m.pendingAt) >= m.confirmAfter:
		// false держится не меньше confirmAfter, и это живой агент: розетка действительно
		// не отвечает (раньше времени подтверждения — остаёмся в ожидании)
		m.committed = StateNoPower
		m.since = m.pendingAt
		m.voltage = nil
		m.pending = false
	}
}

// Snapshot — текущее состояние для отрисовки.
func (m *Machine) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire(m.now())
	if m.agentDown {
		return Snapshot{} // router_down: блок скрыт
	}
	s := Snapshot{State: m.committed, Since: m.since}
	if m.committed == StateOnline && m.voltage != nil {
		v := *m.voltage
		s.Voltage = &v
	}
	return s
}

// Persisted — что сохранять в state.json (состояние и момент его начала).
func (m *Machine) Persisted() (State, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire(m.now())
	return m.committed, m.since
}
