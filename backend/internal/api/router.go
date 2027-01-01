package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/jwtauth/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/agentmcp"
	"github.com/nvr/backend/internal/api/handlers"
	mw "github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/discovery"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/hostagent"
	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/llm"
	"github.com/nvr/backend/internal/notify"
	miniorepo "github.com/nvr/backend/internal/repository/minio"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/service"
	"github.com/nvr/backend/internal/sysinfo"
	"github.com/nvr/backend/internal/telegrambot"
	"github.com/nvr/backend/internal/tunnel"
	"github.com/nvr/backend/internal/watcher"
)

type RouterConfig struct {
	CameraSvc *service.CameraService
	// PTZAutoSvc — авто-возврат PTZ-камеры в домашний пресет.
	// nil допустим: раздел просто не работает.
	PTZAutoSvc *service.PTZAutoService
	// PTZTrackSvc — слежение за человеком.
	PTZTrackSvc *service.PTZTrackService
	EventSvc    *service.EventService
	// CaptionStats — состояние очереди описаний кадров. nil означает
	// «подписи выключены», и список событий не отдаёт это поле.
	CaptionStats func() domain.CaptionQueueStatus
	ACSSvc       *service.ACSService
	// CameraRepo — доступ к камерам для настроек приёма событий.
	//
	// Отдельно от CameraSvc: обработчику нужна только запись одного ключа
	// в settings, и тянуть ради этого весь сервис камер незачем.
	CameraRepo *postgres.CameraRepo
	// CameraAccessSvc — разграничение прав: что какому пользователю видно.
	//
	// nil означает «проверки выключены»: такой сервер покажет весь парк
	// любому вошедшему, поэтому в бою он всегда задан (см. main.go).
	CameraAccessSvc *service.CameraAccessService
	// ACSUserAccessSvc — доступ к контроллерам СКУД: чьи двери открываются.
	ACSUserAccessSvc *service.ACSUserAccessService
	// AccessGrantSvc — выдача прав на объекты (запись из интерфейса).
	AccessGrantSvc *service.AccessGrantService
	// ACSAccessSvc — подсистема доступа: владельцы карт, группы, двери.
	ACSAccessSvc *service.ACSAccessService
	// CardCapture — сбор карт со считывателя контроллера.
	//
	// Нужен, когда номер карты негде прочитать: read_cards у Z5R не
	// отвечает, а на карте номер не напечатан.
	CardCapture *service.CardCaptureManager
	// ACSPlanSvc — планы помещений: схемы этажей с расстановкой устройств.
	ACSPlanSvc *service.ACSPlanService
	// LiveHub — шина событий реального времени (тревоги для клиентов).
	//
	// Передаётся сюда, а не создаётся внутри: в неё публикуют события
	// источники вне роутера — подписчик детекций, служба здоровья камер.
	LiveHub *live.Hub
	// TrackStore — последние рамки кадра по камерам: из них рисуется
	// наложение в живом просмотре. nil допустим: тогда рамок нет.
	TrackStore *live.TrackStore
	// DecisionStore — последние решения детектора: что прошло, что
	// отклонено и почему. nil допустим: страница статистики покажет
	// только срабатывания.
	DecisionStore *live.DecisionStore
	// SwitchSvc — PoE-коммутаторы: питание портов и мониторинг.
	//
	// Отдельный сервис, а не часть камер: коммутатор живёт сам по себе
	// и обслуживает не только камеры, а питание порта — действие над
	// физическим устройством, а не над записью в базе.
	SwitchSvc *service.SwitchService
	// DVRService — видеорегистраторы (DVR/NVR/HVR): карточка, каналы, диск и
	// подключение каналов камерами.
	//
	// nil допустим: тогда раздел просто не работает. Как и у коммутаторов,
	// это не часть камер — у регистратора свои каналы и свой архив, которых у
	// камеры нет.
	DVRService *service.DVRService
	// CameraAPISvc — доступ к камерам по их собственным протоколам:
	// сведения об устройстве, состояние, перезагрузка.
	//
	// Отдельно от CameraSvc: тот работает с нашей базой, этот — с самим
	// устройством. Разные предметы и разные причины отказа.
	CameraAPISvc *service.CameraAPIService
	// CameraFirmwareSvc — обновление прошивок камер OpenIPC и хранилище
	// образов. Отдельно от FirmwareSvc: тот раздаёт образы контроллерам
	// СКУД по своему протоколу, у камер штатный апдейтер sysupgrade.
	CameraFirmwareSvc *service.CameraFirmwareService
	// CameraBackupSvc — резервные копии настроек камер (перед обновлением
	// прошивки копия обязательна: обновление может сбросить настройки).
	CameraBackupSvc *service.CameraBackupService
	// CameraSIPSvc — SIP на камерах OpenIPC: состояние и перевод на наш
	// сервер одной кнопкой из карточки камеры.
	CameraSIPSvc *service.CameraSIPService
	// CameraSDSvc — SD-карта в самой камере: состояние, запись и клипы на
	// карте. Отдельно от архива на сервере: другой носитель и другой
	// владелец файлов.
	CameraSDSvc *service.CameraSDService
	// CameraMCPSvc — MCP-сервер внутри камеры OpenIPC: включение и токен из
	// карточки камеры, вызовы инструментов через наш /mcp.
	CameraMCPSvc *service.CameraMCPService
	FirmwareSvc  *service.FirmwareService
	UserRepo     *postgres.UserRepo
	JWTSecret    string
	WGManager    *tunnel.WireGuardManager
	DB           *pgxpool.Pool
	// Go2rtcAPI — адрес API медиасервера со схемой: через него бэкенд
	// проксирует HLS-запросы браузера.
	Go2rtcAPI string
	// NatsURL отдаётся голосовому шлюзу в списке камер: публикация
	// wake-событий не должна требовать отдельной настройки на шлюзе.
	NatsURL string
	// Адрес медиасервера (go2rtc) для браузера оператора.
	Go2rtcPublicHost string
	Scanner          *service.CameraScanner
	VideoRepo        *miniorepo.VideoRepo
	StorageSvc       *service.StorageService
	// PlateSourceStream — поток, из которого публикатор кадров вырезает зону
	// номеров (main/sub). Нужно интерфейсу: зону рисуют по тому же кадру.
	PlateSourceStream string
	// S3Endpoint, S3StatsURL и S3VolumeMB — сведения о внешнем хранилище для
	// панели: куда пишется архив, сколько там места и где об этом спрашивать.
	// Пустые значения означают локальный диск — тогда они не нужны.
	S3Endpoint   string
	S3StatsURL   string
	S3VolumeMB   int
	RetentionSvc *service.RetentionService
	// Embedder — модель «текст → вектор» для поиска по архиву по смыслу.
	// nil означает, что модель недоступна: поиск по картинке выключен,
	// а остальной архив работает как раньше.
	Embedder handlers.TextEmbedder
	// FaceEmbedder — модель «снимок → вектор лица». Нужна, чтобы назвать
	// человека задним числом: у старых событий вектор лица не сохранён.
	FaceEmbedder handlers.FaceEmbedder
	// FaceAnalyzer — анализ кадра на все лица с качеством. Нужен интеграции
	// датасета; отделён от JWT-пользователей своим токеном.
	FaceAnalyzer handlers.FaceAnalyzer
	// RecognitionSvc — тот же экземпляр, что используют детекции: иначе
	// invalidation после записи сэмпла обновит чужой кэш, и новые кадры
	// начнут влиять на распознавание только через 30 секунд.
	RecognitionSvc *service.RecognitionService
	// VoiceCardEmbedder — вектор говорящего из детектора для голосовой
	// картотеки. nil допустим: картотека тогда честно отвечает «недоступно»,
	// а остальное работает как раньше. Имя отделено от апстримного
	// VoiceEmbedder ниже — это два разных клиента к разным темам NATS.
	VoiceCardEmbedder handlers.VoiceCardEmbedder
	// VoiceSvc -- кэш голосовой галереи и сравнение. Тот же экземпляр нужен
	// подписчику аудио-событий, чтобы подписывать речь говорящим.
	VoiceSvc *service.VoiceService
	// VoiceEmbedder — «звук → вектор говорящего»: эталон голоса из файла.
	VoiceEmbedder handlers.VoiceEmbedder
	// LLM — разбор запроса оператора языковой моделью. nil — словарь.
	LLM *llm.Client
	// TelegramSpeaker — синтез речи для голосовых ответов бота. nil —
	// бот отвечает текстом, и страница настроек честно это покажет.
	TelegramSpeaker handlers.BotSpeaker
	// TelegramBot — тот же помощник для мобильного чата. nil означает, что
	// помощник не настроен: приложение получит понятный отказ, а не пустой
	// экран.
	TelegramBot *telegrambot.Bot
	// SavedSearchSvc — сохранённые поиски и уведомления о совпадениях.
	SavedSearchSvc *service.SavedSearchService
	// WatchSvc — задачи наблюдения: адресные подписки «сообщи мне, если...».
	// nil допустим: раздел просто не работает, остальная система — работает.
	WatchSvc *watcher.Service
	// AudioSvc обеспечивает звук с камер (транскодирование G.711 → AAC)
	AudioSvc *service.AudioService
	// SpeakSvc проговаривает фразы на динамике камеры: ручная озвучка
	// из интерфейса и охраные сценарии. nil — кнопка не показывается.
	SpeakSvc *service.SpeakService
	// SecuritySvc — режимы охраны: зоны, переключение и журнал.
	// nil допустим: раздел просто не работает, остальная система — работает.
	SecuritySvc *service.SecurityService
	// TriggerSvc принимает внешние сигналы: ворота, шлейф, Home Assistant.
	TriggerSvc *service.TriggerService
	// SecurityRules — правила охраны: условие → действия.
	SecurityRules *service.SecurityRuleEngine
	// SecuritySchedules — расписание переключения режимов по времени.
	SecuritySchedules *service.SecurityScheduler
	// HealthSvc собирает показатели здоровья камер OpenIPC (Majestic)
	HealthSvc *service.CameraHealthService
	// SettingsSvc меняет настройки камеры через HTTP API вместо SSH
	SettingsSvc *service.CameraSettingsService
	// PreviewSvc отдаёт кадр с камеры для превью в интерфейсе
	PreviewSvc *service.CameraPreviewService
	// LogsSvc принимает логи с камер и настраивает их отправку
	LogsSvc *service.CameraLogService
	// SyslogSrv — сам приёмник, нужен для счётчиков состояния
	SyslogSrv *service.SyslogServer
	// MajesticSvc следит за стримером и перезапускает его
	MajesticSvc *service.MajesticWatchService
	// MajesticSettings настраивает присмотр и хранит его пороги
	MajesticSettings *service.MajesticSettingsProvider
	// SchemaSettings отдаёт и меняет настройки по схеме самой камеры
	SchemaSettings *service.SchemaSettingsService
	// ImageProfile применяет профили изображения с оглядкой на камеру
	ImageProfile *service.ImageProfileService
	// ExternalRTSPSvc публикует потоки для внешних систем
	ExternalRTSPSvc *service.ExternalRTSPService
	// Notifier отправляет уведомления о событиях (Telegram)
	Notifier *notify.Service
	// WebhookSvc рассылает события внешним подписчикам.
	//
	// Отдельно от Notifier: уведомление в мессенджер и вебхук решают
	// разные задачи — первое адресовано человеку, второе чужой программе.
	WebhookSvc *service.WebhookService
	// HostAgent обращается к службе на хосте для смены времени и сети.
	// Её же панель управления спрашивает о видеокартах и температуре:
	// в контейнере этих датчиков не видно.
	HostAgent *hostagent.Client // TurnCertsDir — каталог сертификата TURN-сервера. Из него интерфейс
	// показывает срок действия сертификата; выпуск выполняет агент
	// на хосте.
	//
	// Пусто — сертификата нет, и это штатное состояние установки без TURN.
	TurnCertsDir string // SysReader снимает показатели сервера для панели управления.
	//
	// Держим отдельный читатель от того, что отдан монитору: скорость
	// сети и загрузка процессора считаются по разнице двух замеров, и
	// два потребителя одного читателя сдвигали бы замеры друг другу —
	// оба видели бы нули через раз.
	SysReader *sysinfo.Reader
	// SIPRepo и SipBuilder — домофония: абоненты, группы вызова, правила.
	//
	// Сборщик конфигурации Asterisk может быть nil: телефония выключена
	// на этой установке. Тогда раздел работает в режиме только базы.
	SIPRepo    *postgres.SipRepo
	SipBuilder *service.SipConfigBuilder
	// SipStatus читает состояние регистрации у Asterisk.
	SipStatus service.SipStatusSource
	// PublicURL — адрес сервера, доступный устройствам. Он прописывается
	// в трубках при автонастройке (см. ProvisionDevice).
	PublicURL string
	// FirmwareBaseURL — адрес сервера, по которому камеры скачивают
	// загруженные нами образы прошивок (sysupgrade --url).
	FirmwareBaseURL string
	// AsteriskWSPort — порт SIP over WebSocket. Приложение получает его
	// вместе со своим номером и паролем: другого способа подключиться к
	// Asterisk у него нет.
	AsteriskWSPort int
	// InstallDir, UpdateRepoURL и UpdateBranch — обновление сервера:
	// каталог установки, адрес репозитория и ветка. Пустые значения
	// означают «решает агент на хосте».
	InstallDir    string
	UpdateRepoURL string
	UpdateBranch  string
	// AppVersion — версия сервера: попадает в файл переноса настроек,
	// чтобы по нему было видно, какой сервер его снял.
	AppVersion string
	// Discovery — объявление сервера в локальной сети (mDNS).
	// nil означает «обнаружение выключено»: сервер работает, но
	// клиенты находят его только по введённому руками адресу.
	Discovery *discovery.Service
}

func NewRouter(cfg RouterConfig) *chi.Mux {
	r := chi.NewRouter()

	// Middleware
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(mw.RequestLogger)
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type"},
		ExposedHeaders:   []string{"Link"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// JWT
	tokenAuth := jwtauth.New("HS256", []byte(cfg.JWTSecret), nil)

	// Handlers
	authH := handlers.NewAuthHandler(cfg.UserRepo, tokenAuth)
	// Линии SIP у учётных записей: у каждого, кто входит в систему, должен
	// быть свой внутренний номер, иначе в журнале вызовов не видно, кто
	// взял трубку. На установке без телефонии сервиса нет — nil.
	var userLines service.UserLineProvisioner
	if cfg.SIPRepo != nil {
		userLines = service.NewUserLineService(cfg.SIPRepo, cfg.SipBuilder)
	}
	// Пользователи и права: сервис один на всё приложение — по нему же
	// middleware проверяет права на каждом запросе (и держит их в кеше).
	userSvc := service.NewUserService(cfg.UserRepo, userLines)
	// Сервис ключей доступа нужен и обработчику карточки пользователя,
	// и middleware входа ниже — объявляем здесь.
	var apiKeySvc *service.APIKeyService
	// Коды подключения приложения: один сервис на две двери — выдача кода
	// из карточки пользователя и обмен кода на токен при входе.
	if cfg.DB != nil {
		userSvc = userSvc.WithInvites(postgres.NewAppInviteRepo(cfg.DB))
	}
	authH = authH.WithAppInvites(userSvc)
	// Ключи доступа: вход без пароля для нативных клиентов (OpenIPC Viewer
	// и подобных). Токен входа живёт сутки, а клиенту на десктопе нужно
	// хранить не пароль, а отзываемый ключ. Без базы ключей нет — тогда
	// middleware пускает только по токену, как раньше.
	if cfg.DB != nil {
		apiKeySvc = service.NewAPIKeyService(postgres.NewAPIKeyRepo(cfg.DB), userSvc)
	}
	apiKeyH := handlers.NewAPIKeyHandler(apiKeySvc)
	discoveryH := handlers.NewDiscoveryHandler(cfg.Discovery)
	userH := handlers.NewUserHandler(userSvc).
		// Признак «в сети» в списке людей: живая линия SIP или свежая
		// активность в панели.
		WithSipStatus(cfg.SipStatus)
	cameraH := handlers.NewCameraHandler(cfg.CameraSvc)
	// Приём событий от самих камер: отдельная настройка камеры, потому что
	// у части парка бортовой детекции нет, а у части она уже включена.
	camEventsH := handlers.NewCameraEventsHandler(cfg.CameraRepo)
	streamH := handlers.NewStreamHandler(cfg.CameraSvc, cfg.Go2rtcAPI, cfg.Go2rtcPublicHost, tokenAuth)
	// WHEP-прокси для мобильного приложения: адрес медиасервера тот же,
	// что у HLS — go2rtc отдаёт и то, и другое с одного API-порта.
	webrtcH := handlers.NewWebRTCHandler(cfg.CameraSvc, cfg.Go2rtcAPI)
	scannerH := handlers.NewScannerHandler(cfg.Scanner)
	if cfg.SIPRepo != nil {
		// Сканер должен отличать уже заведённые домофоны от новых: сверка
		// идёт с абонентами SIP, а не только с камерами.
		scannerH = scannerH.WithSipAccounts(cfg.SIPRepo)
	}
	if cfg.DB != nil {
		// И регистраторы: они живут в своей таблице, а не среди камер,
		// поэтому сверка нужна отдельная.
		scannerH = scannerH.WithRecorders(postgres.NewRecorderRepo(cfg.DB))
	}
	camHealthH := handlers.NewCameraHealthHandler(cfg.HealthSvc)
	camSettingsH := handlers.NewCameraSettingsHandler(cfg.SettingsSvc)
	camPreviewH := handlers.NewCameraPreviewHandler(cfg.PreviewSvc, tokenAuth)
	logsH := handlers.NewLogsHandler(cfg.SyslogSrv, cfg.LogsSvc)
	majesticH := handlers.NewMajesticHandler(cfg.MajesticSvc, cfg.MajesticSettings)
	schemaH := handlers.NewSchemaSettingsHandler(cfg.SchemaSettings)
	imageProfileH := handlers.NewImageProfileHandler(cfg.ImageProfile)
	extRTSPH := handlers.NewExternalRTSPHandler(cfg.ExternalRTSPSvc, cfg.CameraSvc)
	// Список камер умеет отдавать готовые внешние RTSP-адреса (?streams=1) —
	// это нужно нативным клиентам вроде OpenIPC Viewer.
	if cfg.ExternalRTSPSvc != nil {
		cameraH.WithStreams(cfg.ExternalRTSPSvc)
	}
	ptzH := handlers.NewPTZHandler(cfg.CameraSvc).
		WithAuto(cfg.PTZAutoSvc).
		WithTracker(cfg.PTZTrackSvc)
	docsH := handlers.NewAPIDocHandler()
	eventH := handlers.NewEventHandler(cfg.EventSvc)
	if cfg.CaptionStats != nil {
		eventH.WithCaptions(cfg.CaptionStats)
	}
	if cfg.StorageSvc != nil {
		eventH = eventH.WithStorage(cfg.StorageSvc)
	}

	// Подсистема доступа: владельцы карт, группы и двери.
	// Отдельный обработчик, потому что это другая предметная область —
	// люди и права, а не устройства и события.
	acsAccessH := handlers.NewACSAccessHandler(cfg.ACSAccessSvc, cfg.StorageSvc).
		WithCardCapture(cfg.CardCapture)
	// Планы помещений: схемы этажей. Отдельный обработчик, потому что
	// предмет другой — не «кто куда может пройти», а «где это стоит».
	acsPlanH := handlers.NewACSPlanHandler(cfg.ACSPlanSvc, tokenAuth)
	acsH := handlers.NewACSHandler(cfg.ACSSvc).WithLive(cfg.LiveHub)
	// Поток событий для клиентов: тревоги, проходы, состояние каналов.
	// Отдельный обработчик, а не метод событий: у него другой транспорт
	// (долгоживущий HTTP-ответ) и своя проверка токена.
	liveH := handlers.NewLiveHandler(cfg.LiveHub, tokenAuth, userSvc)
	liveH = liveH.WithAPIKeys(apiKeySvc)
	liveH = liveH.WithTracks(cfg.TrackStore)
	// Коммутаторы: питание портов и мониторинг.
	switchH := handlers.NewSwitchHandler(cfg.SwitchSvc)
	// Видеорегистраторы: карточка устройства, каналы, диск.
	//
	// nil допустим — тогда раздел не подключается: без опроса устройств он
	// всё равно показывал бы пустые карточки.
	var recorderH *handlers.RecorderHandler
	if cfg.DVRService != nil {
		recorderH = handlers.NewRecorderHandler(cfg.DVRService)
	}
	// Доступ к камерам по их собственным протоколам.
	cameraAPIH := handlers.NewCameraAPIHandler(cfg.CameraAPISvc)
	// Прошивки камер: адрес для скачивания образа камерой — из настройки,
	// PUBLIC_URL или (если ничего не задано) из адреса запроса.
	camFwBase := cfg.FirmwareBaseURL
	if camFwBase == "" {
		camFwBase = cfg.PublicURL
	}
	camFwH := handlers.NewCameraFirmwareHandler(cfg.CameraFirmwareSvc).WithBaseURL(camFwBase)
	// Резервные копии настроек камер: снять, посмотреть, восстановить.
	camBkH := handlers.NewCameraBackupHandler(cfg.CameraBackupSvc)
	var camSipH *handlers.CameraSIPHandler
	if cfg.CameraSIPSvc != nil {
		camSipH = handlers.NewCameraSIPHandler(cfg.CameraSIPSvc)
	}
	// MCP камеры OpenIPC: включить, выключить, узнать состояние.
	var camMcpH *handlers.CameraMCPHandler
	if cfg.CameraMCPSvc != nil {
		camMcpH = handlers.NewCameraMCPHandler(cfg.CameraMCPSvc)
	}
	// Карта памяти камеры: состояние карты, запись на неё и клипы на карте.
	var camSDH *handlers.CameraSDHandler
	if cfg.CameraSDSvc != nil {
		camSDH = handlers.NewCameraSDHandler(cfg.CameraSDSvc)
	}
	if cfg.CameraBackupSvc != nil {
		camFwH = camFwH.WithBackups(cfg.CameraBackupSvc)
	}
	// Домофония: абоненты, группы вызова и правила — отдельная подсистема.
	// Настройщик устройств нужен и без репозитория: он ходит по сети
	// к самим трубкам, а не в базу.
	sipProvisioner := service.NewFanvilProvisioner()
	var sipH *handlers.SipHandler
	if cfg.SIPRepo != nil {
		sipH = handlers.NewSipHandler(cfg.SIPRepo, cfg.SipBuilder, cfg.SipStatus).
			WithProvisioning(sipProvisioner, cfg.PublicURL).
			// Линия учётной записи и адрес WebSocket-транспорта: без них
			// мобильное приложение не сможет зарегистрироваться.
			WithUserLines(userLines, cfg.AsteriskWSPort).
			// Журнал звонков: его ведёт наблюдатель по событиям Asterisk.
			WithCalls(postgres.NewSipCallRepo(cfg.DB)).
			// Сертификат для TURN: состояние читаем из файла, а выпуск
			// выполняет служба на хосте — контейнеру для этого нужны
			// права, которых у него быть не должно.
			WithTurnCertificate(cfg.HostAgent, cfg.TurnCertsDir, cfg.InstallDir)
	}
	fwH := handlers.NewFirmwareHandler(cfg.FirmwareSvc)
	recH := handlers.NewRecordingHandler(cfg.DB, cfg.VideoRepo, cfg.StorageSvc)
	snapH := handlers.NewSnapshotHandler(cfg.DB, cfg.StorageSvc)
	// Поиск по архиву «по смыслу»: векторы событий плюс модель детектора.
	archiveH := handlers.NewArchiveSearchHandler(cfg.DB, cfg.Embedder).WithLLM(cfg.LLM)
	// Сохранённые поиски: критерии и уведомления о совпадениях.
	savedH := handlers.NewSavedSearchHandler(cfg.SavedSearchSvc)
	// Задачи наблюдения: адресные подписки на события, создаваемые словами.
	watchH := handlers.NewWatchTaskHandler(cfg.WatchSvc)
	// Озвучка фраз на динамике камеры: текст → речь → обратный канал.
	speakH := handlers.NewSpeakHandler(cfg.SpeakSvc)
	// Охрана: режимы, зоны и журнал переключений.
	securityH := handlers.NewSecurityHandler(cfg.SecuritySvc)
	// Внешние сигналы: приём по подписи и настройка источников.
	triggerH := handlers.NewTriggerHandler(cfg.TriggerSvc)
	// Правила охраны: что делать при событии в зоне.
	securityRulesH := handlers.NewSecurityRulesHandler(cfg.SecurityRules)
	securitySchedulesH := handlers.NewSecuritySchedulesHandler(cfg.SecuritySchedules)

	// Проверка доступа к объектам — одна на все обработчики, которые
	// показывают камеру, её поток, её записи или контроллер СКУД.
	//
	// Часть из них работает вне JWT-группы: тег <img>, hls.js и нативные
	// плееры не умеют передавать заголовок Authorization. Такие запросы
	// опознаёт сам guard — по токену из параметра, а не из контекста.
	accessGuard := handlers.NewAccessGuard(cfg.CameraAccessSvc, cfg.ACSUserAccessSvc, userSvc, tokenAuth, apiKeySvc)
	accessH := handlers.NewAccessHandler(
		cfg.AccessGrantSvc, cfg.CameraAccessSvc, cfg.ACSUserAccessSvc,
		cfg.CameraSvc, cfg.ACSSvc, cfg.ACSAccessSvc, userSvc,
	)
	cameraH = cameraH.WithAccess(cfg.CameraAccessSvc)
	camEventsH = camEventsH.WithAccess(cfg.CameraAccessSvc)
	if camMcpH != nil {
		camMcpH = camMcpH.WithAccess(cfg.CameraAccessSvc)
	}
	streamH = streamH.WithGuard(accessGuard)
	webrtcH = webrtcH.WithGuard(accessGuard)
	camPreviewH = camPreviewH.WithGuard(accessGuard)
	// Поток событий: право events.view не отменяет разграничение доступа,
	// иначе тревоги чужих камер уходили бы всем, кому разрешён журнал.
	liveH = liveH.WithGuard(accessGuard)
	eventH = eventH.WithGuard(accessGuard)
	recH = recH.WithGuard(accessGuard)
	if recorderH != nil {
		// Поток архива регистратора играет тег <video>: пользователя
		// опознаём по токену из ссылки, как и у файлов архива.
		recorderH = recorderH.WithGuard(accessGuard)
	}
	snapH = snapH.WithGuard(accessGuard)
	archiveH = archiveH.WithGuard(accessGuard)
	if camSDH != nil {
		camSDH = camSDH.WithGuard(accessGuard)
	}
	// СКУД: контроллеры, двери и журнал проходов.
	acsH = acsH.WithGuard(accessGuard)
	acsAccessH = acsAccessH.WithGuard(accessGuard)
	statsH := handlers.NewStatsHandler(cfg.DB, cfg.SysReader, cfg.HostAgent, cfg.SipStatus).
		WithObjectStorage(cfg.StorageSvc, cfg.S3Endpoint, cfg.S3StatsURL, cfg.S3VolumeMB)
	// Тепловая карта: где и сколько времени находятся люди.
	heatmapH := handlers.NewHeatmapHandler(cfg.DB).WithGuard(accessGuard)
	// Статистика детекции — отдельный обработчик: здесь не железо, а работа
	// системы (что сработало, где и почему). Ограничение по камерам то же,
	// что у журнала событий: нагрузку скрытых камер оператор видеть не должен.
	detStatsH := handlers.NewDetectionStatsHandler(cfg.DB).
		WithGuard(accessGuard).
		WithDecisions(cfg.DecisionStore)
	// Перенос настроек: выгрузка на другой сервер и приём файла с него.
	//
	// После импорта настройки надо применить заново: конфигурация
	// Asterisk собирается в файлы, а пути потоков живут в медиасервере,
	// и без этого сервер продолжил бы работать по прежним данным.
	configH := handlers.NewConfigHandler(cfg.DB, cfg.AppVersion, func(ctx context.Context) error {
		if cfg.SipBuilder != nil {
			if err := cfg.SipBuilder.Sync(ctx); err != nil {
				return err
			}
		}
		if cfg.CameraSvc != nil {
			cfg.CameraSvc.RestoreStreams(ctx)
		}
		return nil
	})
	detH := handlers.NewDetectionSettingsHandler(postgres.NewDetectionSettingsRepo(cfg.DB))
	if cfg.RetentionSvc != nil {
		detH.WithRetention(cfg.RetentionSvc)
	}
	// Настройки движков видеоаналитики: чем и на каком устройстве считать.
	// Перезапуск контейнеров выполняет служба на хосте — у бэкенда нет
	// доступа к docker намеренно (см. handlers/updates.go).
	detEnginesH := handlers.NewDetectionEnginesHandler(
		postgres.NewDetectionSettingsRepo(cfg.DB), cfg.HostAgent, cfg.InstallDir,
	).WithPlateStream(cfg.PlateSourceStream)

	recogH := handlers.NewRecognitionHandler(postgres.NewRecognitionRepo(cfg.DB))
	if cfg.StorageSvc != nil {
		recogH.WithStorage(cfg.StorageSvc)
	}
	if cfg.FaceEmbedder != nil {
		recogH.WithFaceEmbedder(cfg.FaceEmbedder)
	}
	if cfg.VoiceEmbedder != nil {
		recogH.WithSpeaker(cfg.VoiceEmbedder)
	}
	// Интеграция лиц работает на отдельном токене и не зависит от того,
	// есть ли пользовательский JWT: шлюз и демон захвата — не операторы.
	faceIntH := handlers.NewFaceIntegrationHandler(
		postgres.NewRecognitionRepo(cfg.DB), cfg.FaceAnalyzer,
		cfg.RecognitionSvc, cfg.StorageSvc,
	)
	// Голосовая половина картотеки: приём сэмплов, идентификация и
	// совместимый с identity фасад профилей.
	voiceRegH := handlers.NewVoiceRegistryHandler(
		postgres.NewRecognitionRepo(cfg.DB), cfg.VoiceCardEmbedder, cfg.VoiceSvc)

	settingsRepo := postgres.NewDetectionSettingsRepo(cfg.DB)

	// Home Assistant: адрес и долгосрочный токен для действий сценариев
	// (реле ворот, кнопки) и список его сущностей для выбора.
	homeAssistH := handlers.NewHomeAssistantHandler(service.NewHomeAssistantService(cfg.DB))

	// Голосовое общение в Telegram: свои настройки (отвечать голосом,
	// каким голосом, кому можно спрашивать) и проверка связи, проходящая
	// тот же путь, что и настоящий ответ.
	tgBotH := handlers.NewTelegramBotHandler(settingsRepo)
	if cfg.TelegramSpeaker != nil {
		tgBotH = tgBotH.WithSpeaker(cfg.TelegramSpeaker)
	}

	// Чат с системой для мобильного приложения: те же ответы, что в
	// Telegram, но по HTTP. Путь к файлу достаём по идентификатору, когда
	// приложение просит его отдельным запросом.
	recordPath := func(ctx context.Context, id uuid.UUID) (uuid.UUID, string, error) {
		var cameraID uuid.UUID
		var path string
		err := cfg.DB.QueryRow(ctx,
			`SELECT camera_id, file_path FROM recordings WHERE id = $1`, id).
			Scan(&cameraID, &path)
		return cameraID, path, err
	}
	snapshotPath := func(ctx context.Context, id uuid.UUID) (uuid.UUID, string, error) {
		var cameraID uuid.UUID
		var path string
		err := cfg.DB.QueryRow(ctx,
			`SELECT camera_id, snapshot_path FROM detection_events WHERE id = $1`, id).
			Scan(&cameraID, &path)
		return cameraID, path, err
	}
	assistantH := handlers.NewAssistantHandler(cfg.TelegramBot, cfg.StorageSvc, recordPath, snapshotPath)
	if accessGuard != nil {
		assistantH = assistantH.WithGuard(accessGuard)
	}

	notifyH := handlers.NewNotificationHandler(
		settingsRepo,
		postgres.NewNotificationRepo(cfg.DB),
		cfg.Notifier,
	)
	// Регистрация устройств для push: приложение сообщает свой токен при
	// входе и просит забыть его при выходе.
	pushH := handlers.NewPushHandler(postgres.NewPushTokenRepo(cfg.DB))
	webhookH := handlers.NewWebhookHandler(cfg.WebhookSvc)

	// Настройки времени и сети: изменения выполняет служба на хосте,
	// бэкенд только передаёт ей команды и показывает результат.
	hostH := handlers.NewHostHandler(cfg.HostAgent)

	// Время сервера для метки на видео. Клиенты запрашивают его один раз
	// и дальше тикают по смещению своих часов, не дёргая API ежесекундно.
	clockH := handlers.NewClockHandler()
	// установки живут на разных площадках. Сохранённые в интерфейсе
	// адрес, ветка и токен имеют приоритет над значениями .env.
	updatesH := handlers.NewUpdatesHandler(
		cfg.HostAgent, cfg.InstallDir, cfg.UpdateRepoURL, cfg.UpdateBranch,
		settingsRepo,
	)

	audioRepo := postgres.NewAudioRepo(cfg.DB)
	audioH := handlers.NewAudioHandler(audioRepo, cfg.AudioSvc) // Адрес камеры нужен, чтобы определить аудиокодек через ffprobe.
	audioH.WithCameraSource(func(cameraID uuid.UUID) string {
		url, err := cfg.CameraSvc.StreamURLForRecord(context.Background(), cameraID)
		if err != nil {
			return ""
		}
		return url
	})
	// Обратный аудиоканал проверяется по прямому адресу камеры: через
	// go2rtc в SDP видно только `a=recvonly`, и камера с работающим
	// динамиком считалась бы камерой без него.
	audioH.WithBackchannelSource(func(cameraID uuid.UUID) string {
		url, err := cfg.CameraSvc.DirectStreamURL(context.Background(), cameraID)
		if err != nil {
			return ""
		}
		return url
	})
	// Правила подключения к голосовому шлюзу проверяют имя камеры (оно же
	// имя комнаты) и её состояние: выключенной камере шлюзу нечего слушать.
	audioH.WithCameraInfo(func(ctx context.Context, cameraID uuid.UUID) (*domain.Camera, error) {
		return cfg.CameraSvc.Get(ctx, cameraID)
	})
	// Алиас комнаты в go2rtc: шлюз читает поток по имени комнаты, и без
	// алиаса включённая камера молчала бы.
	audioH.WithStreamAlias(func(ctx context.Context, cameraID uuid.UUID, room string) error {
		return cfg.CameraSvc.EnsureRoomAlias(ctx, room, cameraID)
	})
	// Список для голосового шлюза: подключённые камеры со всеми настройками
	// комнат. Свой токен, отдельный от интеграции лиц.
	voiceIntH := handlers.NewVoiceIntegrationHandler(
		cfg.CameraSvc, audioRepo,
		handlers.VoiceIntegrationOptions{
			NatsURL:     cfg.NatsURL,
			RTSPBase:    cfg.CameraSvc.InternalRTSPBase(),
			Credentials: cfg.CameraSvc.PlaybackCredentials,
		},
	)

	// Health check.
	//
	// Два адреса намеренно: `/health` — то, чем пользуются docker и
	// старые скрипты, а `/api/v1/health` — то, что ожидают клиенты:
	// настольное приложение (OpenIPC Viewer) проверяет связь именно
	// по пути API и на `/health` получало 404, показывая «сервер не
	// отвечает» на исправном сервере. Отвечают одинаково и без
	// авторизации: это проверка доступности, а не данных.
	healthOK := func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	}
	r.Get("/health", healthOK)
	// Образ прошивки камеры отдаётся без проверки входа: его скачивает сама
	// камера штатным апдейтером, у которого нет наших токенов, а сам образ
	// секретом не является.
	if camFwH != nil {
		r.Get("/firmware/cameras/{name}", camFwH.DownloadImage)
	}

	// API v1
	r.Route("/api/v1", func(r chi.Router) {
		// Публичные
		r.Get("/health", healthOK)
		r.Post("/auth/login", authH.Login)
		// Приём внешних сигналов: у реле и Home Assistant нет учётной
		// записи на сервере. Вместо неё — подпись тела секретом источника,
		// поэтому маршрут публичный (проверка внутри обработчика).
		r.Post("/hooks/{source}", triggerH.Hook)
		// Вход по коду подключения приложения: код приходит из QR-кода,
		// который показал администратор. Публичный по той же причине, что
		// и вход по паролю: токена у клиента ещё нет.
		r.Post("/auth/qr", authH.QrLogin)
		// Продление сессии: рабочий токен живёт сутки, а клиент продлевает
		// его отдельным долгоживущим токеном, не спрашивая пароль заново.
		// Публичный маршрут — рабочий токен к этому моменту уже истёк.
		r.Post("/auth/refresh", authH.Refresh)
		// Документация API — доступна публично, чтобы клиенты могли
		// построить интеграцию до получения учётных данных.
		r.Get("/docs", docsH.List)

		// Приём событий от контроллера СКУД (push-канал).
		// Контроллер не умеет JWT и не имеет учётной записи на сервере:
		// он опознаётся по IP отправителя, поэтому маршрут вне JWT-группы.
		r.Post("/acs/ingest", acsH.IngestEvent)

		// Приём документов от контроллера Z5R WEB BT (протокол WEBJSON).
		//
		// Отдельный маршрут, а не общий с /acs/ingest, потому что формат
		// другой: контроллер присылает документ со своими операциями
		// (power_on, events, ping) и ждёт в ответ документ с командами.
		// Ответ обязателен — без него контроллер уходит в автономный режим.
		//
		// Маршрут вне JWT-группы по той же причине: контроллер не умеет
		// JWT и опознаётся по IP отправителя.
		r.Post("/acs/z5r/webjson", acsH.Z5RWebJSON)

		// HLS-прокси: вне JWT-группы, т.к. hls.js/нативные плееры
		// не могут передавать Authorization-заголовок для сегментов.
		// Авторизация проверяется внутри ProxyHLS по ?token= query-параметру.
		//
		// HLS нужен нативным клиентам (мобильное приложение, ExoPlayer):
		// MSE — браузерная технология, там её нет. Браузер же берёт MSE.
		r.Get("/cameras/{id}/hls/*", streamH.ProxyHLS)

		// Снапшот: тоже вне JWT-группы, но по другой причине.
		// Кадр вставляется тегом <img> (превью в списке камер), а <img>
		// не умеет отправлять заголовок Authorization. Токен проверяется
		// внутри GetSnapshot из ?jwt= или ?token=.
		r.Get("/cameras/{id}/snapshot", streamH.GetSnapshot)

		// Превью камеры: тоже тег <img>, поэтому вне JWT-группы,
		// токен проверяется внутри обработчика из ?jwt=.
		r.Get("/cameras/{id}/preview", camPreviewH.Get)

		// Поток событий (SSE): тревоги, проходы и состояние каналов
		// для настольного клиента, веб-интерфейса и мобильного приложения.
		//
		// Вне JWT-группы: EventSource в браузере не умеет передавать
		// заголовок Authorization, поэтому токен приходит параметром,
		// а право проверяет сам обработчик. Тот же приём, что у снимков.
		r.Get("/events/stream", liveH.Stream)
		// Живые рамки кадра для наложения поверх видео. Отдельный поток:
		// события пишутся эпизодами, а рамки нужны каждый кадр.
		r.Get("/cameras/{id}/tracks", liveH.Tracks)

		// Снимок события детекции — тоже вне JWT-группы: показывается
		// в теге <img> без возможности передать заголовок.
		//
		// Маршрутов два, и оба нужны:
		//   /events/{id}/snapshot     — события детекции (объекты, лица, номера)
		//   /acs/events/{id}/snapshot — события СКУД (проходы, двери)
		r.Get("/events/{id}/snapshot", snapH.Get)
		r.Get("/acs/events/{id}/snapshot", snapH.GetACS)
		// Звук события аудиодетекции: играется тегом <audio>, который
		// тоже не передаёт заголовок, поэтому токен идёт в query.
		r.Get("/audio/events/{id}/clip", snapH.AudioClip)
		// Файл записи с локального диска: воспроизводится в теге <video>,
		// который не передаёт заголовок Authorization — токен идёт в query.
		r.Get("/recordings/file", recH.File)
		// Запись из архива регистратора: тоже <video>, поэтому вне
		// JWT-группы, а токен и право проверяет guard в обработчике.
		if recorderH != nil {
			r.Get("/recorders/{id}/channels/{channel}/stream", recorderH.Stream)
		}
		// Клип с SD-карты камеры: тоже <video>, поэтому вне JWT-группы;
		// токен и доступ к камере проверяет guard.
		if camSDH != nil {
			r.Get("/cameras/{id}/sdcard/file", camSDH.File)
		}
		// Фрагмент записи между двумя кадрами: отдаётся так же файлом,
		// поэтому токен идёт в query, а не в заголовке.
		r.Get("/recordings/clip", recH.Clip)

		// Эталонные снимки справочников — показываются в теге <img>,
		// поэтому вынесены вне JWT-группы.
		r.Get("/faces/{id}/photo", recogH.FacePhoto)
		r.Get("/plates/{id}/photo", recogH.PlatePhoto)
		// Распознавание и датасет для внешних сервисов. Вне JWT-группы,
		// но за своим токеном: пустой FACE_API_TOKEN закрывает вход.
		r.Route("/integration/faces", handlers.IntegrationFacesRouter(
			handlers.IntegrationTokenFromEnv(), faceIntH))
		// Интеграция с голосовым шлюзом: какие камеры к нему подключены
		// и с какими настройками комнат. Свой токен, отдельный от лиц:
		// шлюзу не нужны ни запись лиц, ни их удаление.
		r.Route("/integration/voice", func(r chi.Router) {
			r.Group(handlers.VoiceIntegrationRouter(
				handlers.VoiceTokenFromEnv(), voiceIntH))
			// Голосовая картотека -- за глобальным выключателем: с ним NVR
			// ведёт себя как апстрим, и нашу надстройку можно снять одной
			// переменной, не откатывая мерж.
			if handlers.VoiceRegistryEnabledFromEnv() {
				r.Group(handlers.VoiceRegistryRouter(
					handlers.VoiceTokenFromEnv(), voiceRegH))
			}
		})
		// Фотографии владельцев карт и подложки планов помещений — тоже
		// в теге <img>. Токен приходит в query-параметре, проверку
		// выполняет обработчик.
		r.Get("/acs/holders/{id}/photo", acsAccessH.HolderPhoto)
		r.Get("/acs/plans/{id}/image", acsPlanH.PlanImage)

		// Защищённые
		r.Group(func(r chi.Router) {
			// Вход: токен сессии или ключ доступа. Свой middleware вместо
			// пары Verifier+Authenticator, потому что ключ — не JWT, и
			// стандартный Authenticator такой запрос отверг бы.
			r.Use(mw.Auth(tokenAuth, apiKeySvc))
			// Проверка прав по разделам: вход подтверждает, КТО пришёл,
			// а это middleware — что ему МОЖНО. До этого права в базе лежали
			// без применения: любая учётка могла открыть дверь или удалить камеру.
			r.Use(mw.RequirePermission(userSvc))

			// Свои данные и права: интерфейс строит по ним меню и кнопки.
			r.Get("/auth/me", authH.Me)

			// Пользователи и права доступа. Право users.manage проверяет
			// middleware по таблице правил в middleware/rights.go.
			r.Get("/users", userH.List)
			r.Get("/users/schema", userH.Schema)
			r.Post("/users", userH.Create)
			r.Put("/users/{id}", userH.Update)
			r.Delete("/users/{id}", userH.Delete)
			// Код подключения мобильного приложения: администратор показывает
			// его сотруднику как QR-код, чтобы тот не набирал ни адрес сервера,
			// ни пароль на телефоне.
			r.Post("/users/{id}/app-invite", userH.AppInvite)

			// Временная блокировка учётной записи: доступ закрывается сразу
			// и на всех устройствах. Право то же — users.manage.
			r.Post("/users/{id}/block", userH.Block)
			r.Post("/users/{id}/unblock", userH.Unblock)

			// Номер SIP в карточке человека. Отдельный маршрут: смена
			// номера ломает уже настроенный телефон, и сохранять её
			// вместе с правкой роли нельзя.
			r.Put("/users/{id}/sip-number", userH.SetSipNumber)

			// Ключи доступа для нативных клиентов. Ключ показывается
			// только в ответе на выдачу: в базе лежит хэш, восстановить
			// нельзя. Вместо идентификатора допускается `me` — свои ключи.
			r.Get("/users/{id}/api-keys", apiKeyH.List)
			r.Post("/users/{id}/api-keys", apiKeyH.Create)
			r.Delete("/users/{id}/api-keys/{keyId}", apiKeyH.Revoke)
			// Права на объекты: какие камеры видны пользователю.
			//
			// Те же право `users.manage`, что и у самой карточки пользователя:
			// выдача доступа — часть управления учётной записью. Проверка
			// доступа к камерам здесь НЕ применяется намеренно: иначе
			// администратор видел бы в дереве выдачи только свои камеры и не
			// смог бы выдать чужие.
			r.Get("/users/{id}/access", accessH.GetUserAccess)
			r.Put("/users/{id}/access", accessH.PutUserAccess)
			r.Get("/users/{id}/access/preview", accessH.Preview)

			// Справочник для формы выдачи: все камеры и группы камер.
			r.Get("/access/catalog", accessH.Catalog)

			// Группы камер — именованные наборы, которые выдают целиком.
			r.Get("/camera-groups", accessH.ListGroups)
			r.Post("/camera-groups", accessH.SaveGroup)
			r.Put("/camera-groups/{id}", accessH.SaveGroup)
			r.Delete("/camera-groups/{id}", accessH.DeleteGroup)

			// Камеры
			r.Get("/cameras", cameraH.List)
			r.Post("/cameras", cameraH.Create)
			// Проверка адреса до сохранения: оператор сразу видит,
			// верны ли логин, пароль и путь потока.
			r.Post("/cameras/probe-stream", cameraH.ProbeStream)

			// Здоровье камер (OpenIPC/Majestic). Маршрут /cameras/health
			// обязан идти до /cameras/{id}, иначе chi примет "health" за id.
			r.Get("/cameras/health", camHealthH.List)
			r.Get("/cameras/{id}/health", camHealthH.Get)
			r.Post("/cameras/{id}/health/collect", camHealthH.Collect)

			// Внешний RTSP-доступ: адрес сервера, порт, учётные данные
			// и список каналов с готовыми ссылками на потоки.
			r.Get("/rtsp/settings", extRTSPH.Settings)
			// Быстрое назначение номера канала камере — чтобы не открывать
			// карточку камеры ради одного поля.
			r.Post("/rtsp/channels/{cameraId}", extRTSPH.AssignChannel)

			// Настройки камеры через API прошивки — без SSH.
			r.Get("/cameras/{id}/settings", camSettingsH.Get)
			r.Patch("/cameras/{id}/settings", camSettingsH.Update)
			r.Post("/cameras/{id}/restart", camSettingsH.Restart)

			// Приём событий от бортовой детекции камеры: источник,
			// классы и склейка повторов. Отдельно от /detection: там
			// наша детекция по кадрам, здесь — события самой камеры.
			r.Get("/cameras/{id}/camera-events", camEventsH.Get)
			r.Put("/cameras/{id}/camera-events", camEventsH.Update)

			// MCP камеры OpenIPC: ассистент смотрит глазами камеры и
			// (на камерах с головой) поворачивает её. Включение и выключение
			// — в карточке камеры; токен наружу не отдаётся.
			if camMcpH != nil {
				r.Get("/cameras/{id}/mcp", camMcpH.Get)
				r.Post("/cameras/{id}/mcp/enable", camMcpH.Enable)
				r.Delete("/cameras/{id}/mcp", camMcpH.Disable)
			}

			r.Get("/cameras/{id}", cameraH.Get)
			r.Patch("/cameras/{id}", cameraH.Update)
			r.Delete("/cameras/{id}", cameraH.Delete)

			// Стримы
			r.Get("/cameras/{id}/stream", streamH.GetStream)
			// Фактические параметры потоков (разрешение, кодек, fps) для
			// карточки камеры: измеряются ffprobe через go2rtc и кэшируются
			// на десять минут.
			r.Get("/cameras/{id}/stream-params", cameraH.StreamParams)
			// Параметры потока для нативного клиента: адрес медиасервера и пути
			// потоков. Права проверяются общим правилом для GET по камере
			// (cameras.view), поэтому клиенту не нужно собирать адрес из
			// внутренних имён go2rtc и хранить логин внешнего RTSP.
			r.Get("/cameras/{id}/client-stream", extRTSPH.ClientStream)
			// (snapshot зарегистрирован выше, вне JWT-группы)

			// WHEP-сессия для нативных клиентов (мобильное приложение).
			//
			// Внутри JWT-группы, в отличие от /hls/: нативный клиент
			// умеет слать Authorization, а прямой путь /webrtc/<id>/whep
			// в nginx открыт всем в локальной сети — он для браузера,
			// который заголовок приложить не может.
			r.Post("/cameras/{id}/webrtc", webrtcH.Whep)

			// PTZ (поворотные камеры, ONVIF)
			r.Get("/cameras/{id}/ptz/status", ptzH.Status)
			r.Post("/cameras/{id}/ptz/move", ptzH.Move)
			r.Post("/cameras/{id}/ptz/stop", ptzH.Stop)
			// Точное смещение в градусах: основа слежения и «шаг вбок»
			// из пульта. ContinuousMove остаётся для удержания кнопки.
			r.Post("/cameras/{id}/ptz/relative", ptzH.RelativeMove)
			r.Get("/cameras/{id}/ptz/presets", ptzH.Presets)
			r.Post("/cameras/{id}/ptz/presets", ptzH.SetPreset)
			r.Delete("/cameras/{id}/ptz/presets/{token}", ptzH.RemovePreset)
			r.Post("/cameras/{id}/ptz/presets/goto", ptzH.GotoPreset)
			// Домашняя позиция: к ней возвращаемся после слежения.
			r.Post("/cameras/{id}/ptz/home/set", ptzH.SetHome)
			r.Post("/cameras/{id}/ptz/home/goto", ptzH.GoHome)
			// Авто-возврат: камера сама едет домой после простоя.
			r.Get("/cameras/{id}/ptz/auto", ptzH.AutoSettings)
			r.Patch("/cameras/{id}/ptz/auto", ptzH.UpdateAutoSettings)
			// Слежение за человеком.
			r.Get("/cameras/{id}/ptz/track", ptzH.TrackSettings)
			r.Patch("/cameras/{id}/ptz/track", ptzH.UpdateTrackSettings)

			// Управление камерой (OpenIPC: Majestic + reboot)
			r.Post("/cameras/{id}/restart-streamer", cameraH.RestartStreamer)
			// Пересоздание пути в медиасервере: поднимает поток, когда
			// камера в сети, но путь в go2rtc остался без источника.
			r.Post("/cameras/{id}/recreate-stream", cameraH.RecreateStream)
			// Время камеры: перевод на наш NTP-сервер и чтение состояния.
			r.Get("/cameras/{id}/ntp", cameraH.GetNTPTime)
			r.Post("/cameras/{id}/ntp", cameraH.ApplyNTPTime)
			r.Post("/cameras/{id}/reboot", cameraH.Reboot)

			// Логи с камер: просмотр, сводка и настройка отправки.
			// Просмотр в защищённой группе: в логах видны адреса,
			// учётные данные в текстах ошибок и внутренние пути
			// камеры — это не та информация, что доступна всем.
			r.Get("/logs", logsH.List)
			r.Get("/logs/summary", logsH.Summary)
			r.Get("/logs/apps", logsH.Apps)
			r.Get("/logs/status", logsH.Status)
			r.Get("/cameras/{id}/logs/remote", logsH.GetRemote)
			r.Post("/cameras/{id}/logs/remote", logsH.SetRemote)

			// Присмотр за Majestic: состояние, ручная проверка,
			// сброс счётчиков и настройки порогов.
			r.Get("/majestic", majesticH.List)
			r.Patch("/majestic/config", majesticH.UpdateConfig)
			r.Get("/cameras/{id}/majestic", majesticH.Get)
			r.Post("/cameras/{id}/majestic/check", majesticH.CheckNow)
			r.Post("/cameras/{id}/majestic/reset", majesticH.Reset)

			// Настройки по схеме самой камеры: состав полей и их границы
			// приходят с устройства, а не заданы у нас. Так новые
			// ключи в прошивке появляются сами, а несуществующие
			// не показываются.
			r.Get("/cameras/{id}/config", schemaH.Get)
			r.Patch("/cameras/{id}/config", schemaH.Update)
			r.Get("/cameras/{id}/config/schema", schemaH.Schema)

			// Профили изображения: список с оценкой применимости,
			// предпросмотр изменений и применение.
			r.Get("/cameras/{id}/image-profiles", imageProfileH.List)
			r.Get("/cameras/{id}/image-profiles/{profile}", imageProfileH.Preview)
			r.Post("/cameras/{id}/image-profiles/{profile}", imageProfileH.Apply)

			// Настройки детекции: зона, линия, классы объектов.
			//
			// GET обязателен и не менее важен, чем PATCH: без него
			// панель детекции в карточке не может прочитать текущие
			// настройки и остаётся пустой. Один раз эта строка уже
			// потерялась при правке соседних маршрутов, и пропажу
			// заметили только глазами — раздел просто исчез из карточки.
			r.Get("/cameras/{id}/detection", detH.GetSettings)
			r.Patch("/cameras/{id}/detection", detH.UpdateSettings)

			// Счётчик пересечений линии: сколько объектов прошло через неё
			// за период, отдельно по направлениям. Нужен, чтобы работу
			// линии было видно сразу, а не только в списке событий.
			r.Get("/cameras/{id}/crossings", eventH.CrossingStats)
			// Подсчёт посетителей: вход и выход по линии, по интервалам и в
			// сводке по камерам. Отдельно от /crossings: тот считает всё по
			// одной камере «здесь и сейчас», а здесь — динамика за период и
			// разбивка по часам/дням для графика.
			r.Get("/visitors", eventH.Visitors)
			r.Get("/visitors/summary", eventH.VisitorsSummary)
			// Тепловая карта камеры: где подолгу стоят люди.
			r.Get("/heatmap", heatmapH.Get)
			// Запись, внутри которой произошло событие: приложение по
			// нажатию на событие сразу открывает видео этого момента.
			r.Get("/events/{id}/recording", recH.ByEvent)
			r.Get("/settings", detH.GetServerSettings)
			r.Patch("/settings", detH.UpdateServerSettings)
			// Предпросмотр автоочистки: что удалится при текущей глубине хранения
			r.Get("/settings/retention", detH.RetentionPreview)

			// Настройки распознавания лиц и автомобильных номеров
			r.Get("/settings/recognition", recogH.GetSettings)
			r.Patch("/settings/recognition", recogH.UpdateSettings)

			// Пороги распознавания на камеру: ракурс и свет у камер разные,
			// и один порог на всех либо склеивает людей, либо дробит одного
			// человека на десятки групп.
			r.Get("/recognition/camera-thresholds", recogH.CameraThresholds)
			r.Put("/recognition/camera-thresholds/{id}", recogH.SetCameraThresholds)

			// Пересчёт векторов лиц при смене модели: вектор — это координаты
			// в пространстве конкретной модели, и старые векторы с новыми
			// несравнимы. Порциями, потому что каждое лицо — прогон ArcFace.
			r.Get("/recognition/faces/reembed", recogH.FacesReembedStatus)
			r.Post("/recognition/faces/reembed", recogH.ReembedFaces)

			// Движки видеоаналитики: что поднято, на процессоре или на
			// видеокарте, с какими моделями и порогами. Отдельно от настроек
			// распознавания: там справочники и правила отбора событий, здесь —
			// чем вообще считать.
			r.Get("/settings/detection", detEnginesH.Get)
			r.Patch("/settings/detection", detEnginesH.Update)
			// Перезапуск контейнеров аналитики. Настройки движков вступают в
			// силу при запуске: веса моделей грузятся в память, и устройство
			// вычислений выбирается там же.
			r.Post("/detection/restart", detEnginesH.Restart)

			// Уведомления о событиях (Telegram).
			// Отдельно от /settings: на этой странице есть проверка связи
			// и журнал отправок, которые не входят в общие настройки сервера.
			r.Get("/settings/notifications", notifyH.Get)
			r.Patch("/settings/notifications", notifyH.Update)
			r.Post("/settings/notifications/test", notifyH.Test)
			// Home Assistant: адрес и долгосрочный токен — под общим
			// /settings (право settings.manage), список сущностей — отдельно:
			// его читает форма сценария, а ей достаточно security.view.
			r.Get("/settings/home-assistant", homeAssistH.Get)
			r.Patch("/settings/home-assistant", homeAssistH.Update)
			r.Post("/settings/home-assistant/test", homeAssistH.Test)
			r.Get("/home-assistant/entities", homeAssistH.Entities)
			r.Get("/settings/notifications/log", notifyH.Log)
			r.Delete("/settings/notifications/log", notifyH.Cleanup)
			// Устройства для push-уведомлений: приложение регистрирует
			// свой токен при входе и снимает при выходе.
			r.Post("/notifications/register", pushH.Register)
			r.Delete("/notifications/register", pushH.Unregister)
			r.Get("/notifications/devices", pushH.Devices)
			// Канал MAX: отдельные настройки, потому что у него свои токен
			// и chat_id, а прокси не нужен — сервис доступен из России.
			// Голосовое общение с системой: настройки бота и проверка
			// связи. Отдельно от уведомлений: у разговора свои правила
			// (отвечать голосом, каким голосом, кому разрешено спрашивать),
			// и сохранение одной страницы не должно затирать другую.
			// Чат с системой из мобильного приложения: вопрос, озвучка
			// ответа и файл, который помощник прислал.
			r.Post("/assistant/ask", assistantH.Ask)
			r.Post("/assistant/voice", assistantH.Voice)
			r.Post("/assistant/speech", assistantH.Speech)
			// GET — для плеера: он умеет играть по адресу с заголовком
			// авторизации, а POST ему недоступен.
			r.Get("/assistant/speech", assistantH.Speech)
			r.Get("/assistant/media/{kind}/{id}", assistantH.Media)

			r.Get("/settings/telegram-bot", tgBotH.Get)
			r.Patch("/settings/telegram-bot", tgBotH.Update)
			r.Post("/settings/telegram-bot/test", tgBotH.Test)

			r.Get("/settings/notifications/max", notifyH.GetMax)
			r.Patch("/settings/notifications/max", notifyH.UpdateMax)
			r.Post("/settings/notifications/max/test", notifyH.TestMax)
			// Push в мобильное приложение: своя страница настроек и
			// отдельная проверка, проходящая весь путь до телефона.
			r.Get("/settings/notifications/push", notifyH.GetPush)
			r.Patch("/settings/notifications/push", notifyH.UpdatePush)
			// Проверка push: проходит весь путь до телефона, иначе
			// включённый канал легко принять за работающий.
			r.Post("/settings/notifications/push/test", notifyH.TestPush)
			// Системные уведомления: пропавшие камеры, перегрузка, память,
			// диск, перегрев. Отдельный раздел, потому что у него свои
			// пороги, а каналы доставки общие с Telegram и MAX.
			r.Get("/settings/notifications/system", notifyH.GetSystem)
			r.Patch("/settings/notifications/system", notifyH.UpdateSystem)

			// Подписки на события (вебхуки).
			//
			// Адрес приёмника — ключ подписки: повторная регистрация того же
			// адреса обновляет запись, а не создаёт вторую. Так интеграция
			// умного дома, зарегистрировавшаяся после перезапуска, не
			// заводит дубль, из-за которого события шли бы в два потока.
			r.Get("/webhooks", webhookH.List)
			r.Post("/webhooks", webhookH.Upsert)
			r.Delete("/webhooks/{id}", webhookH.Delete)

			// Время и сеть сервера. Изменения выполняет служба на хосте:
			// у контейнера системных прав нет намеренно.
			r.Get("/settings/host", hostH.Status)
			r.Patch("/settings/host/time", hostH.UpdateTime)
			r.Patch("/settings/host/network", hostH.UpdateNetwork)
			r.Get("/settings/host/timezones", hostH.Timezones)

			// Управление сервисами стека: список контейнеров, сборка,
			// запуск и загрузка образов. Выполняет агент на хосте — у
			// бэкенда нет доступа к docker. Действия асинхронные: сборка
			// занимает минуты, поэтому ответ приходит сразу, а ход работы
			// читается отдельным запросом.
			r.Get("/settings/host/compose/containers", hostH.ComposeContainers)
			r.Get("/settings/host/compose/status", hostH.ComposeStatus)
			r.Post("/settings/host/compose/build", hostH.ComposeBuild)
			r.Post("/settings/host/compose/up", hostH.ComposeUp)
			r.Post("/settings/host/compose/pull", hostH.ComposePull)

			// Языковая модель: настройки в .env и модели в Ollama. Значения
			// пишет агент на хосте — файл .env бэкенду недоступен.
			r.Get("/settings/host/llm", hostH.HostLlm)
			r.Patch("/settings/host/llm", hostH.HostLlmUpdate)
			r.Post("/settings/host/llm/pull", hostH.HostLlmPull)

			// Версия сервера и обновления из репозитория.
			//
			// Версию узнаём у агента на хосте: источник истины — git-коммит
			// в каталоге установки, а не образ, иначе хеш пришлось бы
			// вшивать в образ при сборке.
			r.Get("/version", updatesH.Version)
			// Время сервера: по нему клиенты рисуют метку на видео,
			// чтобы она совпадала с архивом при сбитых часах клиента.
			r.Get("/time", clockH.Now)

			// Обнаружение в сети: как сервер объявлен для клиентов
			// (mDNS) и поиск серверов в сети для самопроверки.
			// Нужно, когда клиент «не находит сервер»: здесь видно,
			// объявлен ли он вообще.
			r.Get("/discovery", discoveryH.Get)
			r.Get("/discovery/probe", discoveryH.Probe)
			r.Get("/updates/check", updatesH.Check)
			r.Post("/updates/apply", updatesH.Apply)
			r.Post("/updates/rollback", updatesH.Rollback)
			r.Get("/updates/status", updatesH.Status)
			// Справочник известных лиц
			r.Get("/faces", recogH.ListFaces)
			r.Post("/faces", recogH.CreateFace)
			r.Patch("/faces/{id}", recogH.UpdateFace)
			r.Delete("/faces/{id}", recogH.DeleteFace)
			// Объединение дублей: один человек, названный дважды
			r.Post("/faces/{id}/merge", recogH.MergeFaces)

			// Голосовой датасет человека: список, приём и удаление сэмплов.
			// Пути под тем же JWT-доступом, что и карточки лиц, -- это тот же
			// экран «Люди», а не интеграционный канал шлюза.
			if handlers.VoiceRegistryEnabledFromEnv() {
				r.Get("/faces/{id}/voice/samples", voiceRegH.ListSamples)
				r.Post("/faces/{id}/voice/samples", voiceRegH.EnrollByFaceID)
				r.Delete("/faces/{id}/voice/samples/{sampleID}", voiceRegH.DeleteSample)
			}

			// Неопознанные лица: группы похожих кадров и
			// присвоение имени задним числом
			r.Get("/faces/unknown", recogH.UnknownFaces)
			r.Post("/faces/unknown/name", recogH.NameUnknownFace)

			// Где видели это лицо: сравнение эталона с векторами архива,
			// и пересчёт биометрии по уже загруженному снимку
			r.Get("/faces/{id}/appearances", recogH.FaceAppearances)
			r.Post("/faces/{id}/embedding", recogH.RecomputeFaceEmbedding)

			// Справочник известных автомобильных номеров
			// Голосовые отпечатки: «кто сказал» для распознанной речи.
			// Эталон пишется по событию речи — вектор уже посчитан детектором.
			r.Get("/voices", recogH.ListVoices)
			r.Post("/voices", recogH.CreateVoice)
			r.Post("/voices/from-audio", recogH.CreateVoiceFromAudio)
			// Переименовать эталон и привязать его к пользователю
			// (или отвязать) — голос без владельца не годится
			// сценарию «пришла Катя».
			r.Put("/voices/{id}", recogH.UpdateVoice)
			r.Delete("/voices/{id}", recogH.DeleteVoice)

			r.Get("/plates", recogH.ListPlates)
			r.Post("/plates", recogH.CreatePlate)
			r.Patch("/plates/{id}", recogH.UpdatePlate)
			r.Delete("/plates/{id}", recogH.DeletePlate)
			// Объединение дублей номеров: тот же автомобиль,
			// занесённый дважды с разным написанием
			r.Post("/plates/{id}/merge", recogH.MergePlates)

			// Номера, которые встречались в кадре: из этого
			// списка владелец и записывается в справочник
			r.Get("/plates/seen", recogH.SeenPlates)
			r.Post("/plates/seen/name", recogH.NameSeenPlate)
			// Настройки звука: чтение нужно вкладке «Звук» в карточке
			// камеры. Обработчик был, а маршрута чтения не было — вкладка
			// отвечала «настройки недоступны» на каждом открытии.
			r.Get("/cameras/{id}/audio", audioH.GetSettings)
			r.Patch("/cameras/{id}/audio", audioH.UpdateSettings)
			r.Get("/cameras/{id}/audio/status", audioH.Status)
			// Двусторонняя связь: звук оператора идёт на динамик камеры.
			// Доступно только для камер с обратным аудиоканалом.
			r.Post("/cameras/{id}/audio/talk/start", audioH.StartTalk)
			r.Post("/cameras/{id}/audio/talk/chunk", audioH.TalkChunk)
			r.Post("/cameras/{id}/audio/talk/stop", audioH.StopTalk)
			r.Get("/audio/events", audioH.ListEvents)
			r.Get("/audio/classes", audioH.Classes)
			r.Get("/audio/stats", audioH.Stats)

			// Озвучка: система сама говорит в динамик камеры. Отдельно от
			// двусторонней связи — здесь нет микрофона оператора, а есть
			// текст, который произносит синтезатор.
			r.Post("/cameras/{id}/speak", speakH.Speak)
			r.Get("/tts/voices", speakH.Voices)

			// События
			r.Get("/events", eventH.List)
			r.Get("/events/{id}", eventH.Get)
			// Защита от удаления и удаление события из журнала.
			// Защищённое событие не трогает и очистка, и
			// кнопка удаления (409).
			r.Patch("/events/{id}", eventH.SetProtected)
			r.Delete("/events/{id}", eventH.Delete)

			// Записи
			r.Get("/recordings", recH.List)
			r.Get("/recordings/{id}", recH.Get)
			r.Patch("/recordings/{id}", recH.SetProtected)
			r.Delete("/recordings/{id}", recH.Delete)

			// Календарь архива: дни с записями за месяц и раскладка
			// конкретного дня по времени. Отдельные эндпоинты, потому
			// что интерфейсу нужны сводки, а не списки записей.
			r.Get("/recordings/calendar", recH.Calendar)
			r.Get("/recordings/timeline", recH.DayTimeline)
			// Поиск по описанию: «красная машина», «человек с сумкой».
			// Векторы событий считает детектор, сравнение — здесь.
			r.Get("/archive/search", archiveH.Search)

			// Сохранённые поиски: «сообщи, если появится красная машина».
			r.Get("/archive/saved-searches", savedH.List)
			r.Post("/archive/saved-searches", savedH.Create)
			r.Patch("/archive/saved-searches/{id}", savedH.Update)
			r.Delete("/archive/saved-searches/{id}", savedH.Delete)

			// Задачи наблюдения: «сообщи мне, когда увидишь номер 132».
			// Адресные подписки, поэтому живут отдельно от поисков по архиву.
			r.Get("/watch-tasks", watchH.List)
			r.Post("/watch-tasks", watchH.Create)
			// История срабатываний: по ней видно, что именно поймала
			// задача, и можно проверить ложные срабатывания.
			r.Get("/watch-tasks/{id}/hits", watchH.Hits)
			r.Patch("/watch-tasks/{id}", watchH.Update)
			r.Delete("/watch-tasks/{id}", watchH.Delete)

			// Охрана: режимы, зоны и журнал переключений.
			//
			// Режим — состояние объекта, а не настройка камеры, поэтому
			// отдельный раздел: переключать его может оператор на посту,
			// а править зоны — только администратор (права в rights.go).
			r.Get("/security/overview", securityH.Overview)
			r.Post("/security/mode", securityH.SetMode)
			r.Get("/security/modes", securityH.Modes)
			r.Put("/security/modes/{code}", securityH.SaveMode)
			r.Delete("/security/modes/{code}", securityH.DeleteMode)
			r.Get("/security/zones", securityH.Zones)
			r.Put("/security/zones/{id}", securityH.SaveZone)
			r.Delete("/security/zones/{id}", securityH.DeleteZone)
			r.Get("/security/log", securityH.Log)

			// Внешние сигналы: источники и журнал принятых сигналов.
			// Приём — публичный /hooks/{source}, здесь только настройка.
			r.Get("/security/triggers", triggerH.Sources)
			r.Put("/security/triggers/{code}", triggerH.SaveSource)
			r.Delete("/security/triggers/{code}", triggerH.DeleteSource)
			r.Get("/security/trigger-events", triggerH.Events)

			// Правила охраны: условие события → действия (запись, озвучка,
			// уведомление, пресет PTZ).
			r.Get("/security/rules", securityRulesH.List)
			r.Put("/security/rules/{id}", securityRulesH.Save)
			r.Delete("/security/rules/{id}", securityRulesH.Delete)
			// История сработок: по каким кадрам правило сработало и что сделало.
			// Нужна разбором «почему открылась калитка в 12:58».
			r.Get("/security/hits", securityRulesH.Hits)
			// Пропуски: события подходили правилу, но отсеклись порогом
			// или паузой. Отвечает на «лицо распознали, почему сценарий
			// не сработал» — иначе только сверять пороги руками.
			r.Get("/security/rejects", securityRulesH.Rejects)

			r.Get("/security/schedules", securitySchedulesH.List)
			r.Put("/security/schedules/{id}", securitySchedulesH.Save)
			r.Delete("/security/schedules/{id}", securitySchedulesH.Delete)

			// Сигнал от системы с учётной записью (Home Assistant и
			// подобные): тот же путь, что у публичного /hooks, но без
			// секрета в конфигурации чужой системы.
			r.Post("/security/signals/{source}", triggerH.Signal)

			// СКУД
			r.Get("/acs/controllers", acsH.ListControllers)
			r.Post("/acs/controllers", acsH.CreateController)
			r.Get("/acs/controllers/{id}", acsH.GetController)
			r.Put("/acs/controllers/{id}", acsH.UpdateController)
			r.Delete("/acs/controllers/{id}", acsH.DeleteController)
			r.Get("/acs/controllers/{id}/doors", acsH.ListDoors)
			r.Get("/acs/events", acsH.ListEvents)
			r.Post("/acs/doors/{controllerID}/open", acsH.OpenDoor)

			// Карты доступа: серверный справочник и локальная база контроллера.
			r.Get("/acs/cards", acsH.ListCards)
			r.Post("/acs/cards", acsH.CreateCard)
			r.Put("/acs/cards/{cardID}", acsH.UpdateCard)
			r.Delete("/acs/cards/{cardID}", acsH.DeleteCard)
			// Список событий доступа, доступных для съёмки (для интерфейса).
			r.Get("/acs/capture-events", acsH.ListCaptureEvents)
			r.Get("/acs/controllers/{id}/cards", acsH.ListDeviceCards)
			r.Post("/acs/controllers/{id}/cards/sync", acsH.SyncCards)
			r.Post("/acs/controllers/{id}/cards/import", acsH.ImportCards)
			r.Get("/acs/controllers/{id}/cards/learn", acsH.GetCardLearnState)
			r.Post("/acs/controllers/{id}/cards/learn", acsH.StartCardLearn)
			r.Post("/acs/controllers/{id}/cards/learn/cancel", acsH.CancelCardLearn)

			// Режим работы контроллера Z5R.
			//
			// Отдельная группа, потому что у контроллера четыре режима,
			// и от выбранного зависит, работают ли события вообще. Из
			// коробки он настроен на облако производителя, и события
			// уходят туда — поэтому оператору нужен и просмотр режима,
			// и переключение, и отвязка от облака.
			r.Get("/acs/controllers/{id}/workmode", acsH.Z5RWorkmode)
			r.Post("/acs/controllers/{id}/workmode/server", acsH.Z5REnableServerMode)
			r.Post("/acs/controllers/{id}/workmode/unlink-cloud", acsH.Z5RUnlinkCloud)
			r.Post("/acs/controllers/{id}/restart", acsH.RestartController)

			// Подсистема доступа: владельцы карт, группы, двери.
			//
			// Права задаются здесь, а на контроллеры выдаётся результат —
			// какие коды карт пускать в какие зоны. Контроллер про группы
			// и отделы не знает: так система остаётся масштабируемой,
			// и новый контроллер достаточно завести и выдать ему базу.
			r.Get("/acs/holders", acsAccessH.ListHolders)
			r.Post("/acs/holders", acsAccessH.CreateHolder)
			r.Get("/acs/holders/{id}", acsAccessH.GetHolder)
			r.Put("/acs/holders/{id}", acsAccessH.UpdateHolder)
			r.Delete("/acs/holders/{id}", acsAccessH.DeleteHolder)
			// Фотография владельца: загрузка телом запроса. Отдача —
			// в публичной группе выше: снимок показывается в теге <img>,
			// который не умеет передавать заголовок Authorization.
			r.Post("/acs/holders/{id}/photo", acsAccessH.UploadHolderPhoto)
			r.Post("/acs/holders/{id}/cards", acsAccessH.AssignCard)
			r.Delete("/acs/holders/cards/{cardID}", acsAccessH.UnassignCard)

			r.Get("/acs/groups", acsAccessH.ListGroups)
			r.Post("/acs/groups", acsAccessH.CreateGroup)
			r.Get("/acs/groups/{id}", acsAccessH.GetGroup)
			r.Put("/acs/groups/{id}", acsAccessH.UpdateGroup)
			r.Delete("/acs/groups/{id}", acsAccessH.DeleteGroup)

			r.Get("/acs/doors", acsAccessH.ListDoors)
			r.Post("/acs/doors", acsAccessH.CreateDoor)
			r.Put("/acs/doors/{id}", acsAccessH.UpdateDoor)
			r.Delete("/acs/doors/{id}", acsAccessH.DeleteDoor)

			// Полная выдача базы на все контроллеры: нужно при заведении
			// нового устройства, когда права у людей уже настроены.
			r.Post("/acs/sync-all", acsAccessH.SyncAll)
			// Проверка доступа: диагностика прав до того, как человек
			// подойдёт к двери.
			r.Post("/acs/check-access", acsAccessH.CheckAccess)

			// Режим Accept: дверь открывается всем, поднесённые карты
			// записываются. Опасен — включается на срок и выключается сам.
			r.Get("/acs/controllers/{id}/accept", acsAccessH.AcceptState)
			r.Post("/acs/controllers/{id}/accept", acsAccessH.EnableAccept)
			r.Delete("/acs/controllers/{id}/accept", acsAccessH.DisableAccept)

			// Ожидание карты на считывателе контроллера.
			//
			// Отдельно от режима Accept: там дверь открывается всем и
			// карты пишутся в память устройства, а здесь мы только слушаем
			// события и забираем номер карты для назначения пропуска.
			// Дверь при этом не открывается всем.
			r.Get("/acs/controllers/{id}/capture", acsAccessH.CaptureState)
			r.Post("/acs/controllers/{id}/capture", acsAccessH.EnableCapture)
			r.Delete("/acs/controllers/{id}/capture", acsAccessH.DisableCapture)

			// Планы помещений: схемы этажей с расстановкой устройств.
			//
			// Отдельно от СКУД и камер: здесь предмет — место, а не
			// права доступа и не настройки устройств. Точка на плане
			// ссылается на камеру, дверь или контроллер, но ничего
			// в них не меняет.
			r.Get("/acs/plans", acsPlanH.ListPlans)
			r.Post("/acs/plans", acsPlanH.CreatePlan)
			r.Get("/acs/plans/{id}", acsPlanH.GetPlan)
			r.Put("/acs/plans/{id}", acsPlanH.UpdatePlan)
			r.Delete("/acs/plans/{id}", acsPlanH.DeletePlan)
			// Подложка передаётся телом запроса, как фотографии владельцев:
			// не нужно разбирать форму ни серверу, ни клиенту.
			r.Post("/acs/plans/{id}/image", acsPlanH.UploadPlanImage)
			r.Post("/acs/plans/{id}/points", acsPlanH.SavePoint)
			r.Delete("/acs/plans/{id}/points/{pointID}", acsPlanH.DeletePoint)

			// Коммутаторы: питание портов и мониторинг.
			//
			// Отдельно от камер: коммутатор обслуживает не только камеры,
			// а состояние порта (линк, потребление) — это сведения о
			// физическом подключении, которых у самой камеры нет.
			r.Get("/switches", switchH.List)
			r.Post("/switches", switchH.Create)

			// Видеорегистраторы: список, карточка, опрос и подключение
			// каналов камерами. Живут в одном блоке с коммутаторами: это
			// такие же устройства в сети, а не камеры.
			if recorderH != nil {
				r.Get("/recorders", recorderH.List)
				r.Post("/recorders", recorderH.Create)
				r.Get("/recorders/{id}", recorderH.Get)
				r.Patch("/recorders/{id}", recorderH.Update)
				r.Delete("/recorders/{id}", recorderH.Delete)
				r.Post("/recorders/{id}/refresh", recorderH.Refresh)
				r.Post("/recorders/{id}/channels/{channel}/attach", recorderH.AttachChannel)
				r.Delete("/recorders/{id}/channels/{channel}/attach", recorderH.DetachChannel)
				r.Get("/recorders/{id}/channels/{channel}/timeline", recorderH.RecorderTimeline)
			}
			// Поиск рассылает широковещательный запрос, поэтому вынесен
			// отдельно от списка: список читается из базы мгновенно, а
			// поиск ждёт ответа устройств несколько секунд.
			r.Get("/switches/search", switchH.Search)
			// Коммутаторы, которые не умеют наш широковещательный
			// поиск (OpenWrt, веб-интерфейсы): добавляются по адресу,
			// а вид определяется сам, если не задан.
			r.Post("/switches/manual", switchH.AddManual)
			r.Get("/switches/detect", switchH.DetectKind)
			r.Get("/switches/events", switchH.Events)
			r.Get("/switches/{id}", switchH.Get)
			r.Put("/switches/{id}", switchH.Update)
			r.Delete("/switches/{id}", switchH.Delete)
			r.Post("/switches/{id}/poll", switchH.Poll)
			r.Get("/switches/{id}/events", switchH.Events)
			// Таблица MAC-адресов: какие устройства видит коммутатор и на
			// каких портах. Отдельно от карточки, потому что список может
			// быть длинным, а нужен не всегда.
			r.Get("/switches/{id}/mac", switchH.MacEntries)
			// Привязки по таблице MAC: сервер сам решает, какие камеры
			// можно привязать, и не доверяет список клиенту. Между показом
			// предложений и применением таблица могла измениться, а
			// неверная привязка приводит к перезагрузке не той камеры.
			r.Get("/switches/{id}/bind-proposals", switchH.BindProposals)
			r.Post("/switches/{id}/bind-proposals/apply", switchH.ApplyBindings)
			// Действие над портом: перезагрузка питанием, включение и
			// выключение PoE. Действие приходит строкой, а не числовым
			// кодом устройства — клиент не должен уметь формировать
			// опкоды, среди которых есть опасные операции.
			r.Post("/switches/{id}/ports/{port}/action", switchH.PortAction)

			// Привязка камеры к порту коммутатора. Отдельные маршруты, а
			// не поле в карточке камеры: привязка правится и со страницы
			// коммутатора, где камеры распределяют по портам.
			r.Post("/switches/bind", switchH.BindCamera)
			r.Get("/cameras/{cameraID}/switch-link", switchH.CameraLink)
			r.Delete("/cameras/{cameraID}/switch-link", switchH.UnbindCamera)

			// Обращение к самой камере по её собственному протоколу.
			//
			// Отдельно от остальных маршрутов камер: они меняют запись в
			// нашей базе, а эти разговаривают с устройством. Отказ тут
			// бывает от камеры, а не от нас, и это важно различать.
			r.Get("/cameras/{id}/device", cameraAPIH.Overview)
			// Перезагрузка — действие разрушительное: камера уходит из
			// сети на минуту с лишним. Поэтому отдельным маршрутом, а не
			// флагом в общем запросе.
			r.Post("/cameras/{id}/device/reboot", cameraAPIH.Reboot)

			// Прошивки камер: состояние установленн ой сборки, список доступных
			// и запуск обновления штатным апдейтером камеры (sysupgrade).
			r.Get("/cameras/{id}/firmware", camFwH.Status)
			r.Post("/cameras/{id}/firmware", camFwH.Update)
			// Резервные копии настроек камеры: снять, посмотреть, вернуть из
			// копии и удалить.
			r.Get("/cameras/{id}/backups", camBkH.List)
			r.Post("/cameras/{id}/backups", camBkH.Create)
			r.Post("/cameras/{id}/backups/{name}/restore", camBkH.Restore)
			r.Delete("/cameras/{id}/backups/{name}", camBkH.Delete)
			// SIP на камере: что прописано и перевод на наш сервер одной кнопкой.
			if camSipH != nil {
				r.Get("/cameras/{id}/sip", camSipH.Status)
				r.Post("/cameras/{id}/sip/enable", camSipH.Enable)
			}
			// SD-карта камеры: состояние карты, запись на неё и клипы на
			// карте.
			if camSDH != nil {
				r.Get("/cameras/{id}/sdcard", camSDH.Status)
				r.Post("/cameras/{id}/sdcard/records", camSDH.SetRecords)
				r.Get("/cameras/{id}/sdcard/days", camSDH.Days)
				r.Get("/cameras/{id}/sdcard/clips", camSDH.Clips)
			}
			// Хранилище образов прошивок камер на нашем сервере: загрузка,
			// список и удаление.
			r.Get("/firmware/cameras", camFwH.ListImages)
			r.Post("/firmware/cameras", camFwH.UploadImage)
			r.Delete("/firmware/cameras/{name}", camFwH.DeleteImage)

			// Прошивки контроллеров СКУД: образы на сервере и OTA-обновление.
			r.Get("/acs/firmwares", fwH.ListFirmwares)
			r.Post("/acs/firmwares", fwH.UploadFirmware)
			r.Delete("/acs/firmwares/{name}", fwH.DeleteFirmware)
			r.Get("/acs/controllers/{id}/firmware", fwH.GetVersion)
			r.Post("/acs/controllers/{id}/firmware", fwH.StartUpdate)
			r.Get("/acs/controllers/{id}/firmware/update", fwH.GetUpdate)

			// Статистика
			r.Get("/stats", statsH.Get)
			// Статистика детекции: по часам и типам, нагрузка по камерам и
			// живая лента решений с причиной.
			r.Get("/stats/detection", detStatsH.Get)
			r.Get("/stats/detection/log", detStatsH.Log)
			// Журнал решений: почему объект в кадре не стал событием.
			r.Get("/stats/detection/decisions", detStatsH.Decisions)

			// Перенос настроек на другой сервер и приём настроек с него.
			// Это редкая и тяжёлая операция: импорт переписывает всю
			// конфигурацию сразу, поэтому доступен только тому, у кого есть
			// право менять настройки сервера.
			r.Get("/config/export", configH.Export)
			r.Post("/config/import", configH.Import)

			// Сканер камер
			r.Post("/scanner/scan", scannerH.Scan)
			r.Post("/scanner/probe", scannerH.Probe)

			// SIP-домофония: вызывные панели, видеодомофоны, приложения и
			// группы вызова. Маршруты только если репозиторий создан:
			// на установке без домофонии их лучше нет вовсе — тогда
			// интерфейс не покажет раздел, который не работает.
			if sipH != nil {
				r.Get("/sip/schema", sipH.Schema)
				// Реквизиты своей линии: доступны любому вошедшему — без них
				// приложение не зарегистрируется и звонки не придут.
				r.Get("/sip/my-line", sipH.MyLine)
				r.Post("/sip/sync", sipH.Sync)
				// Прописать абонента в самом устройстве (трубки Fanvil).
				r.Post("/sip/provision", sipH.ProvisionDevice)

				r.Get("/sip/accounts", sipH.ListAccounts)
				// Журнал звонков: пропущенные и состоявшиеся вызовы.
				// Его ведёт наблюдатель по событиям Asterisk.
				r.Get("/sip/calls", sipH.Calls)
				r.Post("/sip/accounts", sipH.CreateAccount)
				// Файл настроек линии — для импорта в устройство вручную.
				r.Get("/sip/accounts/{id}/config-file", sipH.ConfigFile)
				// Карточка абонента: настройки, место в группах и то, что
				// об устройстве знает Asterisk.
				r.Get("/sip/accounts/{id}", sipH.GetAccount)
				// Привязка к порту коммутатора: по ней ищут устройство
				// в сети и понимают, чей это порт.
				r.Put("/sip/accounts/{id}/switch", sipH.SetAccountSwitch)
				r.Delete("/sip/accounts/{id}/switch", sipH.ClearAccountSwitch)
				// Настройки телефонии сервера: внешний адрес, видеозвонки.
				r.Get("/sip/settings", sipH.GetSettings)
				r.Put("/sip/settings", sipH.UpdateSettings)
				// Сертификат для TURN: GET — состояние, POST — выпуск.
				// Отдельным маршрутом, а не частью сохранения настроек:
				// выпуск — долгая операция с обращением в интернет, и
				// смешивать её с сохранением формы нельзя.
				r.Get("/sip/turn-certificate", sipH.TurnCertificate)
				r.Post("/sip/turn-certificate", sipH.IssueTurnCertificate)
				r.Put("/sip/accounts/{id}", sipH.UpdateAccount)
				r.Delete("/sip/accounts/{id}", sipH.DeleteAccount)

				r.Get("/sip/groups", sipH.ListGroups)
				r.Post("/sip/groups", sipH.CreateGroup)
				r.Put("/sip/groups/{id}", sipH.UpdateGroup)
				r.Delete("/sip/groups/{id}", sipH.DeleteGroup)
				r.Put("/sip/groups/{id}/members", sipH.SetGroupMembers)

				r.Get("/sip/rules", sipH.ListRules)
				r.Post("/sip/rules", sipH.CreateRule)
				r.Put("/sip/rules/{id}", sipH.UpdateRule)
				r.Delete("/sip/rules/{id}", sipH.DeleteRule)
			}

			// MCP: тот же API для сторонних агентов (Hermes, голосовой
			// шлюз, OpenCode). Права проверяет каждый инструмент сам:
			// middleware видит только путь /mcp и имён инструментов не
			// знает, а инструменты переиспользуют те же обработчики.
			// Preview подключается только при живом сервисе: nil-указатель
			// в интерфейсе выглядел бы подключённым (Preview != nil), а
			// вызов падал бы уже внутри инструмента на пустом сервисе.
			mcpOpts := agentmcp.Options{
				CamerasList:     cameraH.List,
				EventsList:      eventH.List,
				FacesList:       recogH.ListFaces,
				FaceAppearances: recogH.FaceAppearances,
				ArchiveSearch:   archiveH.Search,
				WatchList:       watchH.List,
				WatchCreate:     watchH.Create,
				WatchUpdate:     watchH.Update,
				WatchDelete:     watchH.Delete,
				AssistantAsk:    assistantH.Ask,
				Cameras:         cfg.CameraSvc,
				BotStore:        telegrambot.NewPGStore(cfg.DB),
				Storage:         cfg.StorageSvc,
				Guard:           accessGuard,
				TokenAuth:       tokenAuth,
				PublicURL:       cfg.PublicURL,
				CameraMCP:       cfg.CameraMCPSvc,
			}
			if cfg.PreviewSvc != nil {
				mcpOpts.Preview = cfg.PreviewSvc
			}
			r.Handle("/mcp", agentmcp.Handler(mcpOpts))
		})
	})

	// Совместимый фасад identity: голосовой шлюз и панель людей ходят по
	// старым путям /api/profiles и /api/identify -- держим их на NVR, чтобы
	// отключить identity без правки клиентов. Под тем же глобальным
	// выключателем: выключили -- шлюз уходит на прежний путь.
	if handlers.VoiceRegistryEnabledFromEnv() {
		r.Group(handlers.IdentityCompatRouter(handlers.VoiceTokenFromEnv(), voiceRegH))
	}

	return r
}
