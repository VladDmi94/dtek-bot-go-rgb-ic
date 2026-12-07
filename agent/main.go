// Агент розетки "Smart RGB-IC Switch" (Tuya LAN) — резидентный процесс
// для роутера (OpenWRT).
//
// Каждые 60 с (по умолчанию) подключается к розетке и формирует JSON-отчёт:
//
//	{"online": true, "voltage": 226.1}   // розетка отвечает
//	{"online": false}                    // нет ответа / не разобрать
//	{"online": false, "lwt": true}       // ТОЛЬКО LWT: агент мёртв (публикует broker)
//
// voltage — в вольтах (raw DP 106 × 10); поле отсутствует, если DP 106
// не пришёл. Отчёт пишется в stdout и (если настроен MQTT) публикуется
// на топик (QoS 1, retained) — тот же формат данных.
//
// lwt:true бывает только в Last Will: так подписчик мгновенно отличает
// «агент/роутер недоступны» от «агент жив, но розетка не отвечает»
// (обычный {"online":false}) без догадок по таймерам. Старые подписчики
// поле lwt игнорируют — для них LWT по-прежнему {"online":false}.
//
// Конфигурация — переменные окружения, которые можно держать в .env-файле
// (флаг -env, на роутере: /etc/rgb-ic-go.env, chmod 600). Реальное окружение
// процесса имеет приоритет над файлом. Секретов в исходниках нет.
//
// Розетка (обязательные, кроме TUYA_VERSION):
//
//	TUYA_ADDR       IP розетки в локальной сети
//	TUYA_DEVICE_ID  deviceID розетки
//	TUYA_LOCAL_KEY  localKey (16 символов)
//	TUYA_VERSION    версия протокола (по умолчанию 3.3)
//
// MQTT (задан/не задан — не задан = выключен):
//
//	MQTT_URL   mqtts://host:8883 (обязателен, чтобы включить)
//	MQTT_USER  username
//	MQTT_PASS  password
//	MQTT_TOPIC топик (по умолчанию rgb/rgb-ic-go)
//
// LWT на топик: {"online": false, "lwt": true} (QoS 1, retained) — «агент
// мёртв/сеть пропала» видно broker'ом без доп. магии; при ре-коннекте LWT
// перезаписывается свежим репортом.
//
// Пока MQTT-соединение не установлено, отчёты НЕ публикуются: иначе paho
// копил бы QoS 1 сообщения и после возврата связи выдал бы подписчикам пачку
// устаревших «живых» отчётов.
//
// Флаги:
//
//	-once      одноразовый режим: один отчёт в stdout и выход (0 — в сети, 1 — нет)
//	-interval  период цикла в резидентном режиме (по умолчанию 60s)
//	-env       путь к .env-файлу (по умолчанию .env; если путь задан явно, а файла
//	           нет — ошибка; для умолчания отсутствие файла не ошибка)
//
// Сборка под роутер (aarch64):
//
//	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o rgb-ic-go .
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cB-Sigma/tuyalan"
	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const (
	// топик по умолчанию (env MQTT_TOPIC переопределяет)
	defaultMQTTTopic = "rgb/rgb-ic-go"
)

// Параметры опроса розетки (переменные, а не константы — чтобы тесты могли их сжать).
var (
	// общий бюджет одного опроса: все попытки вместе (дозвон + ответ)
	pollTimeout = 15 * time.Second
	// сколько ждать ответ с данными в одной попытке (розетка отвечает за доли секунды)
	readTimeout = 4 * time.Second
	// сколько попыток сделать, прежде чем объявить розетку недоступной
	maxAttempts = 3
	// пауза между попытками
	retryDelay = 1500 * time.Millisecond
)

// tuyaCfg — параметры розетки (из окружения / .env).
type tuyaCfg struct {
	addr     string
	deviceID string
	localKey string
	version  string
}

// tuya — заполняется в main до первого опроса.
var tuya tuyaCfg

// tuyaCfgFromEnv читает параметры розетки; пропущенные обязательные — ошибкой.
func tuyaCfgFromEnv() (tuyaCfg, error) {
	c := tuyaCfg{
		addr:     os.Getenv("TUYA_ADDR"),
		deviceID: os.Getenv("TUYA_DEVICE_ID"),
		localKey: os.Getenv("TUYA_LOCAL_KEY"),
		version:  os.Getenv("TUYA_VERSION"),
	}
	if c.version == "" {
		c.version = "3.3"
	}
	var missing []string
	for _, kv := range [][2]string{
		{"TUYA_ADDR", c.addr}, {"TUYA_DEVICE_ID", c.deviceID}, {"TUYA_LOCAL_KEY", c.localKey},
	} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("не заданы обязательные параметры: %s (см. .env.example)", strings.Join(missing, ", "))
	}
	return c, nil
}

// parseEnv разбирает .env: строки KEY=VALUE, пустые строки и строки с «#» в начале
// пропускаются, допускается префикс «export ». Значение берётся как есть — без
// подстановок и без inline-комментариев (в localKey бывают $ ( { ? #); внешние
// парные кавычки снимаются. Устойчив к BOM и CRLF (файл правят на Windows).
func parseEnv(r io.Reader) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		line = strings.TrimSpace(line) // снимает и \r
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

// loadEnvFile добавляет значения из файла в окружение процесса. Уже заданные
// переменные окружения не перезаписываются.
func loadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	for k, v := range parseEnv(f) {
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return nil
}

// report — контракт данных (stdout и MQTT-пейлоад).
type report struct {
	Online  bool     `json:"online"`
	Voltage *float64 `json:"voltage,omitempty"` // В
	LWT     bool     `json:"lwt,omitempty"`     // true только в Last Will (агент мёртв)
}

func main() {
	once := flag.Bool("once", false, "одноразовый режим: один отчёт и выход")
	interval := flag.Duration("interval", 60*time.Second, "период цикла (резидентный режим)")
	envPath := flag.String("env", ".env", "путь к .env-файлу с параметрами розетки и MQTT")
	flag.Parse()

	logger := log.New(os.Stdout, "", log.LstdFlags)

	// конфигурация: .env (если есть) + окружение процесса
	envExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "env" {
			envExplicit = true
		}
	})
	if err := loadEnvFile(*envPath); err != nil && (envExplicit || !os.IsNotExist(err)) {
		fmt.Fprintf(os.Stderr, "не удалось прочитать %s: %s\n", *envPath, err)
		os.Exit(2)
	}
	var cfgErr error
	if tuya, cfgErr = tuyaCfgFromEnv(); cfgErr != nil {
		fmt.Fprintln(os.Stderr, cfgErr)
		os.Exit(2)
	}
	if len(tuya.localKey) != 16 {
		fmt.Fprintln(os.Stderr, "предупреждение: TUYA_LOCAL_KEY обычно 16 символов — проверьте значение (пробелы/кавычки?)")
	}

	if *once {
		r := poll(logger)
		printReport(r)
		if !r.Online {
			os.Exit(1)
		}
		return
	}

	logger.Printf("агент розетки запущен: %s, цикл %s", tuya.addr, *interval)

	agent := newAgent(logger)
	if mc := mqttCfgFromEnv(); mc.url != "" {
		agent.enableMQTT(mc)
		logger.Printf("MQTT включён: %s, топик %s", mc.url, agent.topic)
	}

	// первый опрос сразу, затем по тикеру
	go func() {
		agent.tick()
		ticker := time.NewTicker(*interval)
		defer ticker.Stop()
		for range ticker.C {
			agent.tick()
		}
	}()

	// graceful stop по SIGINT/SIGTERM (procd / stop)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	s := <-sig
	logger.Printf("сигнал %s — останов", s)
}

// agent — резидентный агент: опрос + доставка отчёта.
type agent struct {
	logger *log.Logger
	mqtt   mqtt.Client
	topic  string
}

func newAgent(logger *log.Logger) *agent {
	return &agent{logger: logger, topic: defaultMQTTTopic}
}

// enableMQTT — paho-клиент с LWT {"online":false} (retained).
// Если подключение пока не удалось — paho молча ретраит в фоне
// (SetConnectRetry+SetAutoReconnect), агента это не блокирует.
func (a *agent) enableMQTT(mc mqttCfg) {
	host := mc.host()
	if t := os.Getenv("MQTT_TOPIC"); t != "" {
		a.topic = t
	}

	tlsCfg := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: false,
		MinVersion:         tls.VersionTLS12,
	} // RootCAs = nil → системный CA-бандл (LE-сертификат валиден)

	lwt, _ := json.Marshal(report{Online: false, LWT: true})

	opts := mqtt.NewClientOptions().
		AddBroker(mc.url).
		SetClientID("rgb-ic-go-router").
		SetUsername(mc.user).
		SetPassword(mc.pass).
		SetTLSConfig(tlsCfg).
		SetKeepAlive(30*time.Second).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetMaxReconnectInterval(2*time.Minute).
		SetWill(a.topic, string(lwt), 1, true)

	a.mqtt = mqtt.NewClient(opts)
	// дадим шанс подключиться до первого опроса, чтобы первый отчёт не пропал;
	// не успели — paho продолжит ретраить в фоне, агента это не блокирует
	a.mqtt.Connect().WaitTimeout(5 * time.Second)
}

// tick — один цикл: опрос розетки, отчёт в stdout и (если есть) в MQTT.
func (a *agent) tick() {
	r := poll(a.logger)
	b, err := json.Marshal(r)
	if err != nil {
		a.logger.Printf("не удалось сериализовать отчёт: %s", err)
		return
	}
	a.logger.Printf("%s", b)

	if a.mqtt == nil {
		return
	}
	// IsConnectionOpen (а не IsConnected): последний true и во время реконнекта,
	// когда QoS 1 сообщения копятся в очереди и позже уходят пачкой устаревших
	if !a.mqtt.IsConnectionOpen() {
		a.logger.Printf("MQTT не подключён — отчёт не публикуется")
		return
	}
	t := a.mqtt.Publish(a.topic, 1, true, b)
	if t.WaitTimeout(10*time.Second) && t.Error() != nil {
		a.logger.Printf("MQTT publish: %s", t.Error())
	}
}

// poll — один опрос: дозвон до розетки и разбор datapoint'ов.
//
// Единичный сбой (розетка не успела освободить предыдущее подключение, потерялся
// кадр) не должен превращаться в {"online":false}, поэтому неудачная попытка
// повторяется — до maxAttempts раз в пределах pollTimeout. Недоступной розетка
// объявляется, только когда не удалась каждая попытка.
func poll(logger *log.Logger) report {
	ctx, cancel := context.WithTimeout(context.Background(), pollTimeout)
	defer cancel()

	var errs []string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		dps, err := readState(ctx)
		if err == nil {
			if len(errs) > 0 {
				logger.Printf("розетка ответила с %d-й попытки (сбои: %s)", attempt, strings.Join(errs, "; "))
			}
			out := report{Online: true}
			if v, ok := dps["106"].(float64); ok { // В (raw × 10)
				volts := v / 10
				out.Voltage = &volts
			}
			return out
		}
		errs = append(errs, err.Error())
		if attempt == maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(retryDelay):
		}
		if ctx.Err() != nil {
			break
		}
	}
	logger.Printf("розетка недоступна (попыток: %d): %s", len(errs), strings.Join(errs, "; "))
	return report{}
}

// printReport — печать report (одноразовый режим).
func printReport(r report) {
	b, _ := json.Marshal(r)
	fmt.Println(string(b))
}

// mqttCfg — MQTT-настройки из env (пустой URL = выключен).
type mqttCfg struct {
	url  string
	user string
	pass string
}

func (c mqttCfg) host() string {
	u, err := url.Parse(c.url)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

func mqttCfgFromEnv() mqttCfg {
	return mqttCfg{
		url:  os.Getenv("MQTT_URL"),
		user: os.Getenv("MQTT_USER"),
		pass: os.Getenv("MQTT_PASS"),
	}
}

// readState открывает сессию, запрашивает datapoint'ы и закрывает сессию.
func readState(ctx context.Context) (map[string]any, error) {
	c, err := tuyalan.Dial(ctx, tuya.addr, tuya.version, tuya.deviceID, []byte(tuya.localKey), 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := c.Query(); err != nil {
		return nil, err
	}

	// Перед ответом розетка может прислать служебные кадры (heartbeat, подтверждение
	// без данных, status-push): их пропускаем и ждём кадр с datapoint'ами.
	// Recv сам по себе без таймаута (ctx действует только на Dial), поэтому задаём
	// deadline — иначе молчащая розетка повесила бы опрос навсегда.
	deadline := time.Now().Add(readTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	skipped := 0
	for {
		m, err := c.Recv()
		if err != nil {
			if skipped > 0 {
				return nil, fmt.Errorf("ответ с данными не получен (служебных кадров: %d): %w", skipped, err)
			}
			return nil, fmt.Errorf("ответ не получен: %w", err)
		}
		if dps, ok := tuyalan.DPS(m.Payload); ok {
			return dps, nil
		}
		skipped++
	}
}
