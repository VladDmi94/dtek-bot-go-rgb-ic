# dtek-bot-go-rgb-ic

# ⚠️ НЕ РАБОТАЕТ НА ЗАРУБЕЖНЫХ VPS С 2027 ГОДА ⚠️

Telegram-бот, который следит за графиком отключений электричества ДТЭК для одного
адреса и, помимо графика, показывает **текущий статус**: домашняя
Wi-Fi розетка Tuya опрашивается агентом на OpenWRT роутере и сообщает бота через MQTT.

Репозиторий состоит из двух программ и описания инфраструктуры между ними:

| Часть | Где работает | Что делает |
|---|---|---|
| **Бот** (корень репозитория) | VPS | Опрашивает ДТЭК, ведёт карточку в Telegram, подписан на MQTT |
| **Агент** (`agent/`) | Роутер OpenWRT (aarch64) | Опрашивает розетку по LAN и публикует статус в MQTT |
| **Инфраструктура** | VPS | mosquitto (брокер) + stunnel (TLS для агента) |

## Архитектура

```
 [роутер OpenWRT]                             [VPS]
┌───────────────────────────┐                ┌────────────────────────────────────────┐
│ розетка Tuya (LAN)        │                │ stunnel  :8883 (TLS) ──┐               │
│        ▲ опрос розетки    │   TLS 8883     │                        ▼               │
│ агент /usr/bin/rgb-ic-go  │ ═════════════▶ │ mosquitto 127.0.0.1:1883 (plain, auth) │
│ (procd, respawn)          │                │                        │               │
└───────────────────────────┘                │                        ▼               │
                                             │ бот dtek-bot-go ──▶ Telegram (чаты)    │
                                             │   ▲ опрос ДТЭК по таймеру              │
                                             └────────────────────────────────────────┘
```

- Агент периодически (по умолчанию раз в 60с, флаг `-interval`) подключается к розетке (локальный протокол Tuya, без облака) и
  публикует JSON-отчёт в топик `rgb/rgb-ic-go` (QoS 1, retained).
- Брокер mosquitto из Ubuntu собран **без TLS**, поэтому TLS для внешних клиентов
  (агента) терминирует `stunnel` на порту 8883, дальше трафик идёт plain на
  `127.0.0.1:1883`. Бот живёт на том же VPS и подключается к брокеру локально.
- При подключении агент регистрирует Last Will (LWT). Если агент или роутер пропали,
  брокер сам публикует это сообщение, и бот сразу узнаёт об этом.

## Структура репозитория

```
dtek-bot-go/
├── main.go                  бот: цикл опроса, состояние, рассылка, кнопки
├── dtek_parser.go           клиент ДТЭК, разбор ответа, текст карточки
├── pkg/mqttclient/          MQTT-подписчик и state-машина статуса розетки
│   ├── status.go            логика статусов (без paho, тестируется)
│   ├── client.go            обёртка над paho.mqtt.golang v1.4.3
│   ├── format.go            блок «Сейчас»
│   └── status_test.go
├── go.mod, go.sum           модуль бота (module dtek)
├── env.example              шаблон настроек бота (.env)
├── agent/                   отдельный Go-модуль для роутера
│   ├── main.go
│   ├── main_test.go
│   ├── go.mod, go.sum
│   ├── .env.example             шаблон настроек агента
│   └── rgb-ic-go.init.example   procd init-скрипт (без секретов)
└── .gitignore
```

Бот и агент — разные Go-модули (у каждого свой go.mod: разные зависимости, платформы и версии Go), поэтому go build ./... и go test ./... в корне не затрагивают agent/.

---

# Бот

## Что показывает карточка

Бот поддерживает одно сообщение на чат и редактирует его. Блоки сверху вниз:

1. **📢 аварийный блок** — текст `sub_type` от ДТЭК и время работ, пока окно не закончилось.
2. **Сейчас** — статус розетки (см. ниже). Скрыт, если нет связи с роутером.
3. **Сегодня:** — график без уже закончившихся интервалов: 🟢 свет есть, 🔴 нет,
   у 🔴 указана длительность.
4. **Завтра:** — только если на завтра уже есть данные. Любая другая дата
   показывается как `ДД.ММ.ГГГГ:`.
5. **Последнее обновление** — что добавилось/удалилось/изменилось при последнем
   громком изменении; записи пропадают по мере того, как их интервалы заканчиваются, или в полночь.
6. **Обновлено:** — время обновления данных у ДТЭК.

```
Сейчас:
🟢 14:55 · ⚡️ 222.4 V

Сегодня:
🔴 10:00–17:00 · 7 ч
🟢 17:00–19:00
🔴 19:00–24:00 · 5 ч

Обновлено:
14.11.2026 13:32
```

## Громкие и тихие обновления

| Событие | Результат |
|---|---|
| Изменился график группы (учитывается только будущая часть) | **Громко**: новое сообщение со звуком, старое удаляется |
| Появился или изменился `sub_type`, и он выходит за 🔴-интервалы графика (или времени нет) | **Громко** |
| Изменился только текст карточки (закончился интервал, новое «Обновлено», исчез `sub_type`, сменился статус или напряжение в «Сейчас») | Тихо: сообщение редактируется |
| Сообщению ≥ 47.5 ч | Карточка удаляется («сгорает»), подписка остаётся |
| После «сгорания» наступило громкое событие | Приходит новое сообщение |

Блок «Сейчас» **никогда** не вызывает уведомление, только тихое редактирование.
Кнопка под карточкой переключает режим звука: **Включен → Выключен → Ночной**
(в ночном режиме со звуком только с 8:00 до 22:00). Команды: `/start` — включить
отслеживание, `/stop` — отписаться (блокировка также отписывает).

## Блок «Сейчас»: как определяется статус

Агент шлёт:

```json
{"online": true, "voltage": 229.3}   // розетка отвечает
{"online": false}                    // агент жив, розетка не отвечает
{"online": false, "lwt": true}       // только Last Will: агент мёртв (публикует брокер)
```

Правила бота (`pkg/mqttclient/status.go`):

- `online:true` → `🟢 ЧЧ:ММ · ⚡️ N V`.
- `online:false`, который держится **непрерывно** не меньше `MQTT_CONFIRM_AFTER`
  (по умолчанию 50 с: это 2 сообщения при периоде агента 60 с и 3 при 30 с) →
  `🔴 ЧЧ:ММ`. Пока идёт ожидание, карточка не меняется, а любое `online:true`
  сбрасывает его (защита от кратковременных сбоев опроса розетки). Время в строке —
  момент первого `false`.
- `lwt:true` → блок скрывается сразу. Если агент вернулся быстро (меньше 150 с),
  время смены сохраняется; если молчал дольше, отсчёт начинается заново.
- Страховка: 150 с тишины от агента (старый агент без `lwt`, подвисший канал) → блок скрыт.
- Время в строке — это момент, когда бот зафиксировал смену. Если сутки уже
  сменились, показывается с датой: `🟢 14.11.2026 14:55`.
- Состояние и время его начала хранятся в `state.json` (секция `power`), чтобы
  рестарт бота не сбрасывал время.
- Если MQTT не настроен, бот работает как обычно, блока просто нет.

## Настройка бота

Скопируйте `env.example` в `.env` (или задайте переменные окружения).

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | — (обязательна) | токен бота |
| `DTEK_STREET` | — (обязательна) | улица в написании, как в подсказках на сайте ДТЭК |
| `DTEK_HOUSE` | — (обязательна) | номер дома, тоже как в подсказках на сайте ДТЭК |
| `POLL_INTERVAL` | `60` | период опроса ДТЭК, с (по умолчанию 60) |
| `STATE_FILE` | `state.json` рядом с бинарником | файл состояния |
| `MQTT_BROKER` | пусто = выключено | например `127.0.0.1:1883` |
| `MQTT_USER`, `MQTT_PASS` | — | учётные данные брокера |
| `MQTT_TOPIC` | `rgb/rgb-ic-go` | топик |
| `MQTT_STALE_AFTER` | `150` | секунд тишины агента до «роутер недоступен» (при периоде агента 30 с достаточно 90) |
| `MQTT_CONFIRM_AFTER` | `50` | секунд непрерывного «розетка не отвечает» до статуса 🔴 |

ClientID бота в MQTT — `dtek-bot` (у агента другой: `rgb-ic-go-router`).

## Сборка и запуск

```sh
# тесты (pkg/mqttclient)
go test ./...
# под текущую ОС
go build -o bin/dtek-bot-go .
# под VPS (обычно amd64):
$env:GOOS="linux"; $env:GOARCH="amd64"; go build -ldflags="-s -w" -o bin/dtek-bot-go .
```

Версия paho зафиксирована: **`github.com/eclipse/paho.mqtt.golang v1.4.3`**
(в v1.5.x другой API, код не соберётся). После правки зависимостей — `go mod tidy`.

---

# Агент (роутер)

## Настройка: файл `.env`

```sh
cd agent
cp .env.example .env      # затем заполнить
```

| Переменная | Обязательна | Назначение |
|---|---|---|
| `TUYA_ADDR` | да | IP розетки в локальной сети |
| `TUYA_DEVICE_ID` | да | deviceID розетки |
| `TUYA_LOCAL_KEY` | да | localKey (16 символов) |
| `TUYA_VERSION` | нет (3.3) | версия протокола |
| `MQTT_URL` | нет | `mqtts://example:8883`; пусто = публикация выключена |
| `MQTT_USER`, `MQTT_PASS` | нет | учётные данные брокера |
| `MQTT_TOPIC` | нет | по умолчанию `rgb/rgb-ic-go` |

Формат: `KEY=VALUE`, без кавычек и без пробелов вокруг `=`. Значение читается
**как есть**, без подстановок и без inline-комментариев (в `localKey` бывают
`$ ( { ? #`), поэтому файл нельзя подключать командой `source`: его разбирает сам
агент. BOM и CRLF от Windows-редакторов обрабатываются. Переменные окружения
процесса приоритетнее файла.

Агент ищет файл по флагу `-env` (по умолчанию `.env` в текущей папке). Если путь
задан явно, а файла нет или не хватает обязательных параметров, агент завершается с кодом 2.

## Сборка

```sh
cd agent
$env:GOOS="linux"; $env:GOARCH="arm64"; go build -ldflags="-s -w" -o ../bin/rgb-ic-go .
go test ./...             # разбор .env
```

## Деплой на роутер

```sh
scp bin/rgb-ic-go                 root@<IP-РОУТЕРА>:/usr/bin/rgb-ic-go
scp agent/.env                    root@<IP-РОУТЕРА>:/etc/rgb-ic-go.env
scp agent/rgb-ic-go.init          root@<IP-РОУТЕРА>:/etc/init.d/rgb-ic-go
```

На роутере:

```sh
chmod +x /usr/bin/rgb-ic-go /etc/init.d/rgb-ic-go
chmod 600 /etc/rgb-ic-go.env          # scp с Windows уже даёт rw-------, но проверьте
/etc/init.d/rgb-ic-go enable          # автозапуск при загрузке (один раз)
/etc/init.d/rgb-ic-go stop
/etc/init.d/rgb-ic-go start
/etc/init.d/rgb-ic-go status          # running
```

Особенности OpenWRT 25.12.4 / procd:
- shebang `#!/bin/sh /etc/rc.common`; CLI-обёртки `init.d` нет — скрипт
  запускается напрямую (`/etc/init.d/rgb-ic-go start|stop|status|enable|disable`);
- работает только общий `procd_set_param <тип> ...`;
- stdout/stderr уходят в `/dev/null` (отчёт каждый цикл засорял бы syslog),
  наблюдаемость — через MQTT; respawn при падении — по умолчанию в procd.

Самодиагностика без procd:

```sh
/usr/bin/rgb-ic-go -once -env /etc/rgb-ic-go.env
# напечатает JSON-отчёт; код возврата 0 = розетка в сети, 1 = нет, 2 = ошибка конфигурации
```

## Поведение агента

- Раз в период `-interval` (по умолчанию 60 с, у меня в init-скрипте `-interval 30s`):
  опрос розетки, отчёт в stdout и в MQTT (QoS 1, retained). После смены флага — `stop` и `start`.
- Опрос устойчив к сбоям: служебные кадры без данных (heartbeat, подтверждения)
  пропускаются, ожидание ответа ограничено 4 с, неудачная попытка повторяется до 3 раз
  в пределах 15 с. `online:false` публикуется, только если не удалась каждая попытка.
- `voltage` — DP 106 × 10; поле отсутствует, если розетка его не прислала.
- LWT: `{"online":false,"lwt":true}` (QoS 1, retained). Остановка процесса
  (`stop`, падение, пропажа сети) заставляет брокер опубликовать его.
- Пока соединение с брокером не открыто, агент отчёты **не публикует**: иначе
  paho копил бы QoS 1 сообщения и после возврата связи выдал бы пачку устаревших.
- Параметры paho: автореконнект, ретраи подключения, keepalive 30 с, TLS 1.2+ с
  проверкой сертификата (системный CA-бандл).

---

# Инфраструктура на VPS

Ubuntu 24.04. Домен с Let's Encrypt-сертификатом (`example.com`,
сертификаты выпускает/продлевает в моём случаи 3x-ui через acme.sh).

```sh
sudo apt update && sudo apt install -y mosquitto mosquitto-clients stunnel4
```

## mosquitto

Пароль:

```sh
openssl rand -hex 24                                    # запомнить
sudo mosquitto_passwd -c /etc/mosquitto/passwd rgbic    # -c только при первом создании
sudo chown mosquitto:mosquitto /etc/mosquitto/passwd
sudo chmod 640 /etc/mosquitto/passwd
```

> ⚠️ mosquitto роняет права до пользователя `mosquitto` и только потом читает
> файл паролей, поэтому владелец обязан быть `mosquitto`. `mosquitto_passwd`
> перезаписывает файл как `root:root 600`, так что после **любой** смены пароля
> chown/chmod нужно повторить.

Конфиг `/etc/mosquitto/conf.d/rgb-ic-go.conf`:

```
listener 1883 127.0.0.1
password_file /etc/mosquitto/passwd
allow_anonymous false
```

Слушатель только локальный: наружу брокер не смотрит, внешний трафик идёт через stunnel.

## stunnel

`/etc/stunnel/stunnel.conf` (заменить целиком):

```
client = no
cert = /root/cert/example.com/fullchain.pem
key = /root/cert/example.com/privkey.pem

[mosq]
accept = 8883
connect = 127.0.0.1:1883
```

> ⚠️ Без строки `foreground = yes`: в Ubuntu stunnel4 — sysv-скрипт, сам
> демонизируется (`foreground = yes` нужен только под systemd-юнит).

## Запуск, автозапуск, firewall

```sh
sudo systemctl restart mosquitto && sudo systemctl enable mosquitto
sudo service stunnel4 start
sudo ufw allow 8883
ss -lntp | grep -E ':(1883|8883) '     # 127.0.0.1:1883 = mosquitto, 0.0.0.0:8883 = stunnel
```

Если в `systemctl status stunnel4` или в панели висит «Failed to start» после
неудачных попыток: `sudo systemctl reset-failed stunnel4`. Работоспособность
проверяйте по `ss` и `service stunnel4 status`.

## Продление сертификата и stunnel

3x-ui продлевает сертификат ночной задачей `acme.sh --cron`, но **stunnel держит
сертификат в памяти**: пока его не перезапустят, он отдаёт старый, и в день
истечения старого сертификата агент перестанет подключаться (в боте это выглядит
как пропавший блок «Сейчас»). Решение — скрипт-страж, который раз в сутки сравнивает
сертификат на диске с тем, что отдаёт stunnel, и перезапускает его только при
расхождении (или если stunnel не отвечает).

```sh
sudo tee /usr/local/bin/stunnel-cert-check.sh >/dev/null <<'EOF'
#!/bin/sh
# Перезапускает stunnel4, если он отдаёт не тот сертификат, что лежит на диске
# (после автопродления), либо не отвечает вообще.
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

D=example.com
CERT=/root/cert/$D/fullchain.pem

FILE=$(openssl x509 -in "$CERT" -noout -enddate 2>/dev/null) || exit 0
LIVE=$(echo | openssl s_client -connect 127.0.0.1:8883 -servername "$D" 2>/dev/null \
        | openssl x509 -noout -enddate 2>/dev/null)

if [ "$FILE" != "$LIVE" ]; then
	logger -t stunnel-cert "stunnel отдаёт '$LIVE', на диске '$FILE' — перезапуск"
	service stunnel4 stop
	service stunnel4 start
fi
EOF
sudo chmod +x /usr/local/bin/stunnel-cert-check.sh
sudo env -i /usr/local/bin/stunnel-cert-check.sh; echo "код: $?"    # ручной прогон, как в cron
```

Затем `sudo crontab -e` и новая строка **после** существующей задачи 3x-ui:

```
# 1. Обновление SSL-сертификатов 3x-ui
0 0 * * * systemctl stop nginx; /root/.acme.sh/acme.sh --cron --home /root/.acme.sh; systemctl start nginx > /dev/null 2>&1
3 0 * * * /usr/local/bin/stunnel-cert-check.sh
```

Перезапуски видны в `journalctl -t stunnel-cert`. Перезапуск stunnel обрывает
соединение агента на несколько секунд: блок «Сейчас» на мгновение скроется и
вернётся с прежним временем смены, уведомлений это не даёт.

> Не добавляйте `service stunnel4 restart` в строку `acme.sh --cron`: она
> выполняется каждую ночь, а сертификат продлевается раз в ~60 дней.

---

# Эксплуатация

## Где что лежит

| Где | Что |
|---|---|
| VPS `/etc/mosquitto/conf.d/rgb-ic-go.conf` | конфиг mosquitto |
| VPS `/etc/mosquitto/passwd` | пароль MQTT (`mosquitto:mosquitto`, 640) |
| VPS `/etc/stunnel/stunnel.conf` | stunnel (TLS 8883 → 127.0.0.1:1883) |
| VPS `/root/cert/example.com/` | сертификаты (`fullchain.pem`, `privkey.pem`) |
| VPS `/usr/local/bin/stunnel-cert-check.sh` | страж сертификата (cron 00:03) |
| VPS рядом с ботом: `.env`, `state.json` | настройки и состояние бота |
| Роутер `/usr/bin/rgb-ic-go` | бинарник агента (aarch64, static) |
| Роутер `/etc/rgb-ic-go.env` | секреты агента (chmod 600) |
| Роутер `/etc/init.d/rgb-ic-go` | procd init-скрипт |

Ключевые значения: брокер для агента `mqtts://example.com:8883`,
пользователь `rgbic`, топик `rgb/rgb-ic-go`, ClientID агента `rgb-ic-go-router`,
ClientID бота `dtek-bot`.

## Статус

| Что | Команда |
|---|---|
| Агент | `/etc/init.d/rgb-ic-go status` (роутер) |
| Текущий отчёт | `mosquitto_sub ... -C 1` (ниже) |
| mosquitto | `systemctl status mosquitto`, `sudo tail /var/log/mosquitto/mosquitto.log` |
| stunnel | `service stunnel4 status`, `ss -lntp \| grep 8883` |

Лога агента нет (stdout → `/dev/null`), всё важное видно в retained-сообщении.

## Проверка каждого слоя руками

```sh
# 1) розетка отвечает (на роутере):
/usr/bin/rgb-ic-go -once -env /etc/rgb-ic-go.env

# 2) MQTT-аутентификация (на VPS, локально):
mosquitto_sub -h 127.0.0.1 -p 1883 -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/#' -v

# 3) TLS-канал (на VPS, как ходит агент; sudo — /root не читается):
sudo mosquitto_sub -h example.com -p 8883 --tls-use-os-certs \
  -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/#' -v

# 4) retained-сообщение (свежий отчёт):
sudo mosquitto_sub -h example.com -p 8883 --tls-use-os-certs \
  -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/rgb-ic-go' -v -C 1

# 5) поток отчётов с временными метками (видны паузы и серии online:false):
mosquitto_sub -h 127.0.0.1 -p 1883 -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/rgb-ic-go' -F '%I %p'
```

`--cafile` у `mosquitto_sub` может ругаться «certificate verify failed» (особенность
trust-store); `--tls-use-os-certs` — именно так проверяет Go-агент.

Ручные тесты трёх статусов бота (без роутера):

```sh
# online
mosquitto_pub -h 127.0.0.1 -p 1883 -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/rgb-ic-go' \
  -m '{"online":true,"voltage":228.4}' -q 1 -r
# no_power (повторять раз в 30 с минуту: false должен держаться ≥ MQTT_CONFIRM_AFTER)
mosquitto_pub -h 127.0.0.1 -p 1883 -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/rgb-ic-go' \
  -m '{"online":false}' -q 1 -r
# агент/роутер недоступны (то, что публикует брокер как LWT)
mosquitto_pub -h 127.0.0.1 -p 1883 -u rgbic -P '<ПАРОЛЬ>' -t 'rgb/rgb-ic-go' \
  -m '{"online":false,"lwt":true}' -q 1 -r
```

LWT-тест полного контура: `stop` агента на роутере → на VPS `sub -C 1` должен
показать `{"online":false,"lwt":true}` (брокер замечает обрыв примерно за 45 с,
keepalive 30 с × 1.5), `start` → в течение минуты снова `{"online":true,...}`.

## Обновление

- **Бот:** собрать, заменить бинарник на VPS, перезапустить.
- **Агент:** собрать (`agent/`), `scp` бинарник на роутер, затем
  `/etc/init.d/rgb-ic-go stop && /etc/init.d/rgb-ic-go start`.
- **Настройки агента** (TUYA_*, MQTT_*): править `/etc/rgb-ic-go.env` на роутере и
  перезапускать агент; init-скрипт при этом менять не нужно.

## Смена MQTT-пароля (три места, менять за один заход)

```sh
# 1) VPS: брокер
openssl rand -hex 24
sudo mosquitto_passwd /etc/mosquitto/passwd rgbic        # БЕЗ -c (заменить, не создать)
sudo chown mosquitto:mosquitto /etc/mosquitto/passwd
sudo chmod 640 /etc/mosquitto/passwd
sudo systemctl restart mosquitto

# 2) роутер: MQTT_PASS в /etc/rgb-ic-go.env, затем stop/start агента
# 3) VPS: MQTT_PASS в .env бота, затем перезапуск бота
```

## Миграция или пересбор VPS

Нужно воспроизвести: два конфига (mosquitto, stunnel), файл паролей,
сертификаты для домена, `ufw allow 8883`, страж сертификата с cron, бот с `.env`;
на роутере в `/etc/rgb-ic-go.env` указать новый `MQTT_URL`. Домен с валидным
сертификатом предпочтительнее голого IP (TLS на IP без SAN не проверяется).

---

# Траблшутинг

| Симптом | Что смотреть |
|---|---|
| Блока «Сейчас» нет в карточке | Бот: задан ли `MQTT_BROKER`, есть ли в логе «MQTT: подключено». Агент: `sub -C 1` вернул свежий отчёт? Если там `lwt:true` или тишина — агент/роутер недоступны. Если `online:false` (без `lwt`) идёт меньше `MQTT_CONFIRM_AFTER` — ждёт подтверждения |
| Блок пропал надолго, `sub -C 1` показывает `lwt:true` | Агент не подключается: сертификат stunnel (проверьте даты, см. выше), пароль, сеть/DNS на роутере, ufw 8883 |
| `sub -C 1` ничего не возвращает | Жив ли процесс на роутере: `ps \| grep rgb-ic-go`; `/etc/init.d/rgb-ic-go status` |
| Агент жив, но не коннектится | TLS: `openssl s_client -connect example:8883 -servername example.com`; пароль: `mosquitto_sub -d` — «Protocol error» = аутентификация |
| Агент завершился с кодом 2 | Нет или не читается `/etc/rgb-ic-go.env`, либо не хватает `TUYA_ADDR`/`TUYA_DEVICE_ID`/`TUYA_LOCAL_KEY` (запустить руками с `-once`, сообщение выведется в stderr) |
| `Unable to open pwfile` в логе mosquitto | `chown mosquitto:mosquitto` и `chmod 640` на файл паролей |
| `Unknown configuration variable "ca_certificate"` | В конфиге mosquitto лишние TLS-опции: брокер без TLS, убрать (TLS держит stunnel) |
| `Address already in use (98)` у stunnel | `sudo pkill stunnel4`, затем `service stunnel4 start`; `ss -lntp \| grep 8883` |
| «Insecure file permissions on .../privkey.pem» | Предупреждение (файлы в `/root`), можно игнорировать |
| Иногда проскакивает 🔴 при живой сети | Смотреть, что реально публикует агент (п. 5 в «Проверка каждого слоя руками»). Если приходят `online:false` по одному-два раза подряд — агент не смог опросить розетку: включите на время лог агента (`procd_set_param stdout 1` и `stderr 1` в init-скрипте, затем `logread -e rgb-ic-go`): строки «ответила с N-й попытки» и «недоступна (попыток: 3)» покажут причину. Реже опрашивать розетку (`-interval 60s`) или проверить, не держит ли её LAN-подключение другое приложение |
| Напряжения нет в строке «Сейчас» | Розетка прислала ответ без DP 106: поле `voltage` отсутствует, `online` при этом true |
| Агент «завис» | `/usr/bin/rgb-ic-go -once -env /etc/rgb-ic-go.env`; при LAN-проблемах `ping <TUYA_ADDR>` |

---

# Разработка

```sh
go vet ./... && go test ./...              # бот и pkg/mqttclient
cd agent && go vet ./... && go test ./...  # агент
```