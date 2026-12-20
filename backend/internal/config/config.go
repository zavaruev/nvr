package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	Port        int
	DatabaseURL string
	JWTSecret   string
	LogLevel    string
	LogFormat   string
	WGInterface string
	NatsURL     string
	// MQTTURL — адрес внешнего MQTT-брокера (умный дом, автоматизации).
	//
	// Пусто означает, что шина выключена: установка без брокера работает
	// как раньше. Это штатное состояние, а не забытая настройка.
	MQTTURL string
	// MQTTTopicPrefix — корень тем, по умолчанию nvr. Свой префикс, а не
	// frigate: на одном брокере может жить и настоящий Frigate, и
	// перезапись его retained-сообщений сломала бы обе системы.
	MQTTTopicPrefix string
	// MQTTClientID пуст — имя соберётся из имени хоста.
	MQTTClientID string
	// MQTTControlEnabled разрешает управляющие set-топики. По умолчанию
	// выключено: доступ к брокеру не должен сам по себе позволять
	// отключить детекцию или запись.
	MQTTControlEnabled bool
	// MQTTAccessEnabled разрешает публикацию событий СКУД (имена людей,
	// номера карт) в nvr/access. Отдельно от камерной шины.
	MQTTAccessEnabled bool
	// MQTTStatsInterval, MQTTAudioOffDelay и MQTTEventTTL — периоды
	// статистики, удержания звукового ON и закрытия события без клипа.
	MQTTStatsInterval int
	MQTTAudioOffDelay int
	MQTTEventTTL      int
	// LLMBaseURL — адрес OpenAI-совместимого сервера (Ollama, llama.cpp,
	// vLLM) для разбора запросов к архиву. Пусто — модель не настроена,
	// запрос разбирает словарь, и поиск работает без неё.
	LLMBaseURL string
	LLMModel   string
	LLMAPIKey  string
	// LLMTimeoutSec — сколько ждать ответа модели. Поиск не должен
	// зависать, пока модель загружается.
	LLMTimeoutSec int
	// CaptionEnabled включает описания событий зрячей моделью: по ним
	// работает полнотекстовый поиск («женщина в красном платье»).
	// Требует видеокарты и отдельной загрузки модели.
	CaptionEnabled bool
	CaptionModel   string
	// CaptionMaxTokens — предел токенов ответа при описании кадра.
	// Reasoning-моделям облачных провайдеров на подпись нужно намного
	// больше прежних 120: бюджет уходит на внутреннее рассуждение до
	// текста подписи (подробнее — llm.Config.CaptionMaxTokens).
	CaptionMaxTokens int
	// Go2rtcAPI — адрес API медиасервера go2rtc (регистрация потоков,
	// список, статус). Со схемой: запросы идут через net/http.
	Go2rtcAPI string
	// Go2rtcRTSP — адрес RTSP go2rtc без схемы и порта приёма: по нему
	// ffmpeg забирает звук камеры для перекодирования.
	Go2rtcRTSP string
	// RTSPTransport — транспорт RTSP до самих камер: "tcp" (по умолчанию)
	// или "udp". UDP нужен камерам, которые по TCP отвечают «453 Live
	// memory budget is full»: у них не хватает памяти на буфер сессии.
	RTSPTransport string
	// Go2rtcPublicHost — адрес go2rtc, по которому до него дойдёт браузер
	// оператора. Внутри Docker это `host.docker.internal:1984`, а клиенту
	// нужен внешний адрес или адрес в сети камер.
	Go2rtcPublicHost string
	// MinioEndpoint — адрес S3-хранилища архива. Пусто означает, что S3
	// не используется и снимки с записями ложатся на локальный диск (см.
	// service.StorageService). Это штатное состояние, а не забытая
	// настройка: публичные образы MinIO убраны из реестров, и контейнера
	// с ним при установке может не быть вовсе.
	MinioEndpoint string
	// MinioPublicEndpoint — адрес MinIO, доступный браузеру. Нужен для
	// presigned-ссылок: внутри Docker это `minio:9000`, а клиенту нужен
	// внешний адрес. Если пуст, берётся MinioEndpoint.
	MinioPublicEndpoint string
	MinioUseSSL         bool
	MinioAccessKey      string
	MinioSecretKey      string
	MinioBucket         string
	// S3StatsURL — адрес API самого хранилища (SeaweedFS master, порт 9333
	// на машине-хранилище). По нему берётся свободное место: S3 API такого
	// не отдаёт, а оператору нужно видеть, что место кончается, до того как
	// запись встанет.
	//
	// Пусто — статистика места не показывается, остаются только состояние
	// «доступно/недоступно» и размер архива. Это нормальное значение по
	// умолчанию: не каждое внешнее хранилище разрешает опрос своего API.
	S3StatsURL string
	// PlateSourceStream — из какого потока камеры вырезается зона номеров:
	// "main" или "sub". Должно совпадать с PLATE_SOURCE_STREAM публикатора
	// кадров: по этому значению интерфейс выбирает кадр, на котором оператор
	// рисует зону номеров, и расхождение сдвигает зону.
	PlateSourceStream string
	// S3VolumeMB — размер файла тома в хранилище. Нужен, чтобы перевести
	// количество свободных томов в гигабайты; должен совпадать со значением
	// на машине-хранилище.
	S3VolumeMB int
	// RecordBufferDir — каталог для сегментов записи, из которых собираются клипы
	RecordBufferDir string
	// AudioClipDir — каталог для звуковых фрагментов (события аудиодетекции)
	AudioClipDir string
	// HostAgentSocket — сокет службы на хосте, через который меняются
	// часовой пояс и сеть. Каталог монтируется из хоста.
	HostAgentSocket string
	// SyslogListen — адрес, на котором приёмник слушает логи с камер.
	SyslogListen string
	// SyslogAdvertise — адрес, который прописывается камерам как приёмник.
	//
	// Отличается от SyslogListen: сервер может слушать на всех интерфейсах
	// (":514"), а камерам нужно назвать конкретный адрес, иначе они не
	// поймут, куда отправлять. Обычно это адрес сервера в сети камер.
	SyslogAdvertise string
	// LogRetentionDays — сколько дней хранить логи с камер.
	LogRetentionDays int
	// InstallDir — каталог установки на хосте. По нему агент находит
	// git-коммит работающей версии и обновляется из репозитория.
	//
	// Пусто означает каталог по умолчанию в самом агенте (/opt/nvr):
	// при типовой установке задавать его не нужно.
	InstallDir string
	// FCMCredentialsFile — ключ сервисного аккаунта Firebase для push
	// в мобильное приложение.
	//
	// Лежит вне репозитория: им можно отправлять уведомления от имени
	// проекта. Пусто или файла нет — канал выключен, и это штатное
	// состояние: установка работает и без приложения.
	FCMCredentialsFile string
	// TurnCertsDir — каталог с сертификатом TURN-сервера.	//
	// Монтируется только на чтение: интерфейс показывает срок действия
	// сертификата, а выпускает его агент на хосте — контейнеру для этого
	// нужны права, которых у него быть не должно.
	//
	// Пусто — установка без TURN: интерфейс покажет, что сертификата нет.
	TurnCertsDir string
	// UpdateRepoURL — адрес репозитория, откуда берутся обновления.
	//
	// Не вшит в код намеренно: установки живут на разных площадках
	// (GitHub, GitVerse, локальное зеркало), и адрес задаётся при установке.
	UpdateRepoURL string
	// UpdateBranch — ветка для обновления, обычно main.
	UpdateBranch string
	// PublicURL — адрес этого сервера, доступный из сети устройств.
	//
	// Нужен там, где устройство само обращается к серверу и адрес ему надо
	// назвать явно: контроллер Z5R получает его в настройках режима, и
	// угадать адрес нашего сервера в своей сети он не может.
	//
	// Не путать с адресом для браузера (MediamtxPublicHost): здесь нужен
	// адрес, по которому сервер виден со стороны контроллеров и камер.
	PublicURL string // FirmwareBaseURL — адрес сервера, по которому камеры скачивают
	// загруженные нами образы прошивок (sysupgrade --url).
	//
	// Нужен отдельно от PublicURL: PUBLIC_URL может быть внешним адресом
	// или не задан вовсе (тогда его определяют по адресу запроса), а
	// камера живёт в своей локальной сети и видит сервер по её адресу.
	// Пусто — берётся PUBLIC_URL, а если и он пуст — адрес запроса.
	FirmwareBaseURL string // AsteriskConfigDir — каталог конфигурации Asterisk. Туда сервер
	// записывает файлы абонентов и правил вызова, собранные из базы.
	//
	// Пусто — значит SIP-домофония не настроена: сервер не трогает
	// конфигурацию Asterisk. Это штатное состояние для установки, где
	// телефония не нужна: контейнер Asterisk в таком развёртывании
	// просто не запускается (профиль `sip`).
	AsteriskConfigDir string
	// AsteriskAMIAddr — адрес интерфейса управления Asterisk (AMI).
	// Через него сервер перезагружает конфигурацию, не разрывая звонки.
	AsteriskAMIAddr string
	AsteriskAMIUser string
	// AsteriskAMISecret — пароль AMI. Пусто означает, что перезагрузка
	// недоступна: файлы будут записаны, но подхватятся только после
	// перезапуска Asterisk.
	AsteriskAMISecret string
	// AsteriskWSPort — порт SIP over WebSocket.
	//
	// Приложения (телефон, браузер, десктоп) подключаются к Asterisk только
	// так: у старого драйвера WebSocket нет вовсе. Порт задан в http.conf
	// Asterisk; сервер сообщает его приложению вместе с номером и паролем,
	// чтобы настройку не пришлось вписывать руками.
	AsteriskWSPort int
	// AsteriskSIPPort — UDP-порт chan_pjsip: на нём подключаются устройства
	// (панели, мониторы, трубки) и приложения по WebSocket.
	//
	// Порт штатный — 5060: раньше его занимал старый драйвер chan_sip, но он
	// убран целиком (plans/pjsip-realtime-migration.md), а устройствам менять
	// настройки не пришлось — они подключаются туда же, куда и раньше.
	AsteriskSIPPort int
	// TelegramBotEnabled включает голосовое общение с системой в Telegram.
	//
	// Работает на том же токене, что и уведомления: второй бот у оператора
	// означал бы два чата для одного разговора. Токен не задан — бот просто
	// ждёт настройки и не мешает установке без Telegram.
	TelegramBotEnabled bool
	// TelegramBotChats — чаты, которым разрешено задавать вопросы.
	//
	// Пусто — разрешён только chat_id из настроек уведомлений: туда система
	// и так пишет тревоги, значит получатель доверенный. Перечисление
	// открывает бота для группы или второго оператора.
	TelegramBotChats []string
	// TelegramBotPollTimeout — сколько секунд Telegram держит запрос
	// getUpdates. Это long polling: чем дольше, тем меньше пустых запросов.
	TelegramBotPollTimeout int
	// TelegramBotMaxVoiceSec ограничивает длину голосового сообщения.
	// Минута с запасом покрывает вопрос, а часовая запись распознаётся
	// дольше, чем человек готов ждать.
	TelegramBotMaxVoiceSec int

	// MDNSEnabled включает объявление сервера в локальной сети: клиенты
	// (настольное приложение, мобильный клиент) находят его сами, без
	// набора адреса. Включать руками не нужно — работает по умолчанию;
	// выключают там, где multicast в сети запрещён правилами.
	MDNSEnabled bool
	// MDNSName — имя установки, каким его видит пользователь в списке
	// найденных серверов. Пусто — берётся имя хоста.
	MDNSName string
}

func Load() (*Config, error) {
	// Загружаем .env если есть (не ошибка если нет)
	_ = godotenv.Load()

	cfg := &Config{
		Port:        envInt("PORT", 8080),
		DatabaseURL: envStr("DATABASE_URL", "postgres://nvr:nvr@localhost:5432/nvr?sslmode=disable"),
		JWTSecret:   envStr("JWT_SECRET", "change-me-in-production"),
		LogLevel:    envStr("LOG_LEVEL", "info"),
		LogFormat:   envStr("LOG_FORMAT", "console"),
		WGInterface: envStr("WG_INTERFACE", ""),
		NatsURL:     envStr("NATS_URL", "nats://localhost:4222"),
		// MQTT: пустой адрес выключает шину целиком. Остальные значения
		// имеют смысл только вместе с адресом и повторяют умолчания
		// пакета mqtt.
		MQTTURL:            envStr("MQTT_URL", ""),
		MQTTTopicPrefix:    envStr("MQTT_TOPIC_PREFIX", "nvr"),
		MQTTClientID:       envStr("MQTT_CLIENT_ID", ""),
		MQTTControlEnabled: envBool("MQTT_CONTROL_ENABLED", false),
		MQTTAccessEnabled:  envBool("MQTT_ACCESS_ENABLED", false),
		MQTTStatsInterval:  envInt("MQTT_STATS_INTERVAL", 60),
		MQTTAudioOffDelay:  envInt("MQTT_AUDIO_OFF_DELAY", 30),
		MQTTEventTTL:       envInt("MQTT_EVENT_TTL", 600),
		// Разбор запросов к архиву языковой моделью. По умолчанию выключен:
		// сервер без видеокарты обходится словарём и не тратит процессор
		// на модель, которая нужна только поиску.
		LLMBaseURL:    envStr("LLM_BASE_URL", ""),
		LLMModel:      envStr("LLM_MODEL", "qwen2.5:3b-instruct"),
		LLMAPIKey:     envStr("LLM_API_KEY", ""),
		LLMTimeoutSec: envInt("LLM_TIMEOUT_SEC", 25),
		// Подписи к событиям. По умолчанию выключены: без видеокарты
		// одна подпись занимает секунды и отнимает её у детекции.
		CaptionEnabled:   envBool("CAPTION_ENABLED", false),
		CaptionModel:     envStr("CAPTION_MODEL", "qwen2.5vl:3b"),
		CaptionMaxTokens: envInt("CAPTION_MAX_TOKENS", 120),
		// Медиасервер: go2rtc вместо go2rtc (см. plans/go2rtc-migration.md).
		//
		// API и RTSP — два разных порта: по API бэкенд регистрирует потоки,
		// по RTSP ffmpeg забирает звук камеры.
		Go2rtcAPI:     envStr("GO2RTC_API", "http://localhost:1984"),
		Go2rtcRTSP:    envStr("GO2RTC_RTSP", "localhost:8554"),
		RTSPTransport: envStr("RTSP_TRANSPORT", "tcp"),
		// Адрес go2rtc, по которому до него дойдёт браузер оператора.
		//
		// Отличается от Go2rtcAPI: тот используется бэкендом внутри
		// docker-сети (localhost или имя контейнера). Если подставить его
		// в ссылку для браузера, браузер будет стучаться в свой собственный
		// localhost и соединение не установится.
		Go2rtcPublicHost: envStr("GO2RTC_PUBLIC_HOST", ""),
		MinioEndpoint:    envStr("MINIO_ENDPOINT", ""), MinioPublicEndpoint: envStr("MINIO_PUBLIC_ENDPOINT", ""),
		MinioUseSSL:       envBool("MINIO_USE_SSL", false),
		MinioAccessKey:    envStr("MINIO_ACCESS_KEY", "minioadmin"),
		MinioSecretKey:    envStr("MINIO_SECRET_KEY", "minioadmin"),
		MinioBucket:       envStr("MINIO_BUCKET", "nvr-recordings"),
		PlateSourceStream: envStr("PLATE_SOURCE_STREAM", "main"),
		S3StatsURL:        envStr("S3_STATS_URL", ""),
		// Значение по умолчанию 1024 совпадает с S3_VOLUME_MB в
		// docker-compose.yml — иначе свободное место в интерфейсе
		// разойдётся с реальным в разы.
		S3VolumeMB:      envInt("S3_VOLUME_MB", 1024),
		RecordBufferDir: envStr("RECORD_BUFFER_DIR", "/var/lib/nvr/buffer"),
		AudioClipDir:    envStr("AUDIO_CLIP_DIR", "/var/lib/nvr/audio"),
		HostAgentSocket: envStr("HOST_AGENT_SOCKET", "/run/nvr-agent/agent.sock"),
		SyslogListen:    envStr("SYSLOG_LISTEN", ":514"),
		// Пусто — значит адрес определяет сам сервис (первый не-loopback
		// адрес хоста). Это разумное значение по умолчанию: в типовой
		// установке камеры и сервер в одной сети, и подставлять что-то
		// руками не нужно.
		SyslogAdvertise:  envStr("SYSLOG_ADVERTISE", ""),
		LogRetentionDays: envInt("LOG_RETENTION_DAYS", 30),
		// Каталог установки и адрес обновлений: пустые значения означают
		// «решает агент», поэтому умолчаний здесь нет, кроме ветки.
		InstallDir: envStr("NVR_INSTALL_DIR", ""),
		// Ключ Firebase: путь к файлу сервисного аккаунта. Пусто — push в
		// приложение выключен.
		FCMCredentialsFile: envStr("FCM_CREDENTIALS_FILE", ""),
		// Каталог сертификата TURN монтируется из установки только на
		// чтение; пусто — сертификата нет, интерфейс так и покажет.
		TurnCertsDir:  envStr("TURN_CERTS_DIR", ""),
		UpdateRepoURL: envStr("UPDATE_REPO_URL", ""),
		UpdateBranch:  envStr("UPDATE_BRANCH", "main"),
		// Пусто — значит адрес определяет сам сервис по адресу запроса.
		PublicURL: envStr("PUBLIC_URL", ""),
		// Адрес, по которому камеры скачивают наши образы прошивок.
		// Пусто — пробуем PUBLIC_URL, затем адрес запроса.
		FirmwareBaseURL: envStr("FIRMWARE_BASE_URL", ""),
		// По умолчанию пусто: конфигурацию Asterisk правим только если
		// её каталог смонтирован явно (см. docker-compose.yml).
		AsteriskConfigDir: envStr("ASTERISK_CONFIG_DIR", ""),
		AsteriskAMIAddr:   envStr("ASTERISK_AMI_ADDR", "127.0.0.1:5038"),
		AsteriskAMIUser:   envStr("ASTERISK_AMI_USER", "nvr"),
		AsteriskAMISecret: envStr("ASTERISK_AMI_SECRET", ""),
		AsteriskWSPort:    envInt("ASTERISK_WS_PORT", 8088),
		AsteriskSIPPort:   envInt("ASTERISK_SIP_PORT", 5060),
		// Обнаружение в сети: включено по умолчанию — без него клиенту
		// приходится вводить адрес руками, и ошибка в одной цифре
		// выглядит как «сервер не отвечает».
		// Голосовое общение в Telegram. Включено по умолчанию: если бот
		// настроен для тревог, разговор с ним — естественное продолжение.
		// Пустой токен означает «настройка ещё не сделана», и бот ждёт.
		TelegramBotEnabled:     envBool("TELEGRAM_BOT_ENABLED", true),
		TelegramBotChats:       envList("TELEGRAM_BOT_CHATS"),
		TelegramBotPollTimeout: envInt("TELEGRAM_BOT_POLL_TIMEOUT", 25),
		TelegramBotMaxVoiceSec: envInt("TELEGRAM_BOT_MAX_VOICE_SEC", 120),
		MDNSEnabled:            envBool("MDNS_ENABLED", true),
		MDNSName:               envStr("MDNS_NAME", ""),
	}

	if cfg.JWTSecret == "change-me-in-production" {
		fmt.Println("⚠ WARNING: using default JWT_SECRET, change in production!")
	}

	return cfg, nil
}

func envStr(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func envInt(key string, defaultVal int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return defaultVal
}

func envBool(key string, defaultVal bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return defaultVal
}

// envList читает список через запятую: «-1001234567890, 987654321».
//
// Пустые элементы пропускаются: в настройке легко оставить лишнюю запятую,
// и пустой chat_id не должен попадать в список разрешённых.
func envList(key string) []string {
	raw := os.Getenv(key)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}
