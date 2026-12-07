package mqttclient

import (
	"encoding/json"
	"log"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang" // v1.4.3
)

// Config — настройки подписчика. Пустой Broker = подписчик выключен (New вернёт nil).
type Config struct {
	Broker     string // «127.0.0.1:1883» или «tcp://127.0.0.1:1883»
	User       string
	Pass       string
	Topic      string        // по умолчанию rgb/rgb-ic-go
	ClientID   string        // по умолчанию dtek-bot (НЕ rgb-ic-go-router — это ID агента)
	StaleAfter time.Duration // по умолчанию DefaultStaleAfter

	// ConfirmAfter — сколько непрерывно должно идти online:false до статуса «нет
	// питания»; по умолчанию DefaultConfirmAfter.
	ConfirmAfter time.Duration
}

// Client — paho-подписчик + state-машина.
type Client struct {
	m      *Machine
	c      mqtt.Client
	topic  string
	logger *log.Logger
}

// New создаёт клиента (ещё не подключённого). Broker пуст -> nil.
func New(cfg Config, logger *log.Logger) *Client {
	if strings.TrimSpace(cfg.Broker) == "" {
		return nil
	}
	if logger == nil {
		logger = log.Default()
	}
	broker := strings.TrimSpace(cfg.Broker)
	if !strings.Contains(broker, "://") {
		broker = "tcp://" + broker
	}
	if cfg.Topic == "" {
		cfg.Topic = "rgb/rgb-ic-go"
	}
	if cfg.ClientID == "" {
		cfg.ClientID = "dtek-bot"
	}
	cl := &Client{
		m:      NewMachine(cfg.StaleAfter, cfg.ConfirmAfter, nil),
		topic:  cfg.Topic,
		logger: logger,
	}

	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(cfg.ClientID).
		SetUsername(cfg.User).
		SetPassword(cfg.Pass).
		SetKeepAlive(30 * time.Second).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second).
		SetMaxReconnectInterval(time.Minute).
		SetCleanSession(true). // подписка не переживает реконнект -> подписываемся в OnConnect
		SetOnConnectHandler(cl.onConnect).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			cl.logger.Printf("MQTT: соединение потеряно: %s", err)
		})
	cl.c = mqtt.NewClient(opts)
	return cl
}

// Restore — восстановить состояние из state.json (вызывать до Start).
func (cl *Client) Restore(stateName string, sinceUnix int64) {
	if cl == nil || sinceUnix <= 0 {
		return
	}
	cl.m.Restore(ParseState(stateName), time.Unix(sinceUnix, 0))
}

// Start — неблокирующее подключение: при недоступном брокере paho ретраит в фоне.
func (cl *Client) Start() {
	if cl == nil {
		return
	}
	cl.c.Connect() // токен не ждём: ConnectRetry + AutoReconnect
}

// Stop — корректное отключение.
func (cl *Client) Stop() {
	if cl == nil {
		return
	}
	cl.c.Disconnect(250)
}

// Snapshot — текущий статус (nil-клиент = MQTT выключен = StateUnknown).
func (cl *Client) Snapshot() Snapshot {
	if cl == nil {
		return Snapshot{}
	}
	return cl.m.Snapshot()
}

// Persisted — состояние и момент его начала (unix) для state.json.
func (cl *Client) Persisted() (string, int64) {
	if cl == nil {
		return "", 0
	}
	s, since := cl.m.Persisted()
	if s == StateUnknown {
		return StateUnknown.String(), 0
	}
	return s.String(), since.Unix()
}

func (cl *Client) onConnect(c mqtt.Client) {
	cl.logger.Printf("MQTT: подключено, подписка на %s", cl.topic)
	cl.m.Connected()
	t := c.Subscribe(cl.topic, 1, cl.onMessage)
	go func() {
		t.Wait()
		if err := t.Error(); err != nil {
			cl.logger.Printf("MQTT: подписка не удалась: %s", err)
		}
	}()
}

func (cl *Client) onMessage(_ mqtt.Client, msg mqtt.Message) {
	var p Payload
	if err := json.Unmarshal(msg.Payload(), &p); err != nil {
		cl.logger.Printf("MQTT: не разобран payload %q: %s", msg.Payload(), err)
		return
	}
	cl.m.Message(p, msg.Retained())
}
