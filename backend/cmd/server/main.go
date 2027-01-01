package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	// Профилировщик нужен на живой установке: «сервер съел память» иначе
	// разбирается только догадками. Слушает он лишь localhost, поэтому
	// снаружи недоступен.
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nvr/backend/internal/api"
	"github.com/nvr/backend/internal/api/handlers"
	"github.com/nvr/backend/internal/cameraevents"
	"github.com/nvr/backend/internal/caption"
	"github.com/nvr/backend/internal/config"
	"github.com/nvr/backend/internal/discovery"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/hostagent"
	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/llm"
	"github.com/nvr/backend/internal/monitor"
	"github.com/nvr/backend/internal/mqtt"
	natspkg "github.com/nvr/backend/internal/nats"
	"github.com/nvr/backend/internal/notify"
	miniorepo "github.com/nvr/backend/internal/repository/minio"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/service"
	"github.com/nvr/backend/internal/service/acs"
	"github.com/nvr/backend/internal/sysinfo"
	"github.com/nvr/backend/internal/telegrambot"
	"github.com/nvr/backend/internal/tunnel"
	"github.com/nvr/backend/internal/watcher"
	"github.com/nvr/backend/pkg/logger"
	"github.com/rs/zerolog/log"
)

func main() {
	// Загрузка конфигурации
	cfg, err := config.Load()
	if err != nil {
		log.Fatal().Err(err).Msg("failed to load config")
	}

	// Профилировщик на localhost: по дампу heap видно, что именно держит
	// память, когда контейнер убивает по лимиту. Отдельный порт, а не
	// маршрут API: он не должен быть доступен ни снаружи, ни клиентам.
	go func() {
		if err := http.ListenAndServe("127.0.0.1:6060", nil); err != nil {
			log.Warn().Err(err).Msg("профилировщик памяти недоступен")
		}
	}()

	// Инициализация логгера
	logger.Init(cfg.LogLevel, cfg.LogFormat)

	// Часовой пояс берём из системы на старте: он уже мог быть изменён,
	// а группировка дней в архиве зависит от него. Без этого календарь
	// показывал бы дни по UTC до первой правки через интерфейс.
	//
	// Источник — запасной путь по файлу: основной способ узнать пояс
	// появится ниже, когда будет создан клиент агента (он читает значение
	// у самой системы, а файл в контейнере может устареть).
	handlers.LoadTimezoneFromSystem()
	log.Info().Str("timezone", handlers.ActiveTimezone()).Msg("часовой пояс загружен")

	// Подключение к БД
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	db, err := postgres.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to connect to database")
	}
	defer db.Close()

	// Запуск миграций
	if err := postgres.RunMigrations(db, "file://migrations"); err != nil {
		log.Fatal().Err(err).Msg("failed to run migrations")
	}

	// Инициализация репозиториев
	cameraRepo := postgres.NewCameraRepo(db)
	eventRepo := postgres.NewEventRepo(db)
	acsRepo := postgres.NewACSRepo(db)
	acsCardRepo := postgres.NewACSCardRepo(db)
	acsAccessRepo := postgres.NewACSAccessRepo(db)
	acsPlanRepo := postgres.NewACSPlanRepo(db)
	userRepo := postgres.NewUserRepo(db)
	// Настройки детекции и хранилища нужны и API, и подписчику событий.
	detectionSettingsRepo := postgres.NewDetectionSettingsRepo(db)

	// Инициализация сервисов
	// Медиасервер — go2rtc: через его API бэкенд регистрирует потоки камер,
	// а браузер получает WebRTC/HLS (см. plans/go2rtc-migration.md).
	go2rtcAPI := cfg.Go2rtcAPI
	cameraSvc := service.NewCameraService(cameraRepo, go2rtcAPI).
		WithTransport(cfg.RTSPTransport).
		// Запись и клипы читают внутренний поток go2rtc, а не камеру
		// напрямую: у камер ограничено число RTSP-сессий, и лишние
		// подключения мешали открыть поток зрителю.
		WithGo2rtcRTSP(cfg.Go2rtcRTSP)

	// Авто-возврат PTZ в домашний пресет. При старте останавливает
	// камеры (ContinuousMove мог остаться в движении) и дальше следит
	// за простоем.
	ptzAutoSvc := service.NewPTZAutoService(cameraSvc)
	go ptzAutoSvc.Run(context.Background())

	eventSvc := service.NewEventService(eventRepo)

	// СКУД-адаптеры
	acsManager := acs.NewManager(acsRepo)
	acsSvc := service.NewACSService(acsManager, acsCardRepo, cameraRepo, eventRepo).
		// Адрес сервера для устройств, которые сами к нам обращаются:
		// контроллер Z5R получает его в настройках режима работы, и угадать
		// адрес нашего сервера в своей сети он не может.
		WithPublicURL(cfg.PublicURL)

	// Сбор карт со считывателя контроллера.
	//
	// Нужен там, где номер карты негде прочитать: read_cards у Z5R не
	// отвечает, а на самой карте номер не напечатан. Оператор включает
	// ожидание, подносит карту к считывателю двери, и номер попадает в
	// интерфейс. Слушаем события до сохранения в журнал, поэтому карта,
	// поднесённая для назначения пропуска, не выглядит в журнале проходом.
	cardCapture := service.NewCardCaptureManager()
	cardCapture.StartAutoExpire(context.Background())
	acsSvc.WithCardCapture(cardCapture)

	// Подсистема доступа: владельцы карт, группы и двери.
	//
	// Права задаются здесь, а на контроллеры выдаётся результат. Служба
	// связывается со СКУД через WithACS: выдача базы на устройства — её
	// задача, но считать права она умеет без устройств, и связь задаётся
	// отдельно, чтобы подсистема работала и до инициализации СКУД.
	acsAccessSvc := service.NewACSAccessService(acsAccessRepo, acsCardRepo).
		WithACS(acsSvc)

	// Фоновый сбор событий СКУД: адаптеры отдают поток, но без подписки
	// события никуда не сохранялись. Запускаем после старта БД.
	defer acsSvc.Stop()
	go acsSvc.StartEventCollectors(context.Background())

	// WireGuard-менеджер (если указан интерфейс)
	var wgManager *tunnel.WireGuardManager
	if cfg.WGInterface != "" {
		wgManager, err = tunnel.NewWireGuardManager(cfg.WGInterface)
		if err != nil {
			log.Warn().Err(err).Str("iface", cfg.WGInterface).Msg("wireguard manager init failed, continuing without")
		}
	}

	// Шина событий реального времени: тревоги для рабочих мест.
	//
	// Создаётся до источников: в неё публикуют и подписчик детекций,
	// и приём событий СКУД, и она же передаётся в роутер для потока.
	// Источники не знают, кто слушает, а клиенты — откуда пришло событие.
	liveHub := live.NewHub()
	// Последние рамки кадра по камерам: наложение в просмотре рисуется
	// по ним, а не по событиям (события пишутся эпизодами).
	trackStore := live.NewTrackStore()
	// Тепловая карта: где и сколько времени стоят люди. Считается по тем же
	// рамкам кадра, что и наложение, — других данных со всеми объектами нет,
	// а события прорежены фильтрами. Периодический сброс в базу отдельной
	// горутиной: на горячем пути обработчика треков поход в базу недопустим.
	heatmapCollector := live.NewHeatmapCollector()
	go live.RunHeatmapFlusher(context.Background(), heatmapCollector, db, 30*time.Second)

	// Слежение PTZ: читает последние рамки и ведёт человека короткими
	// RelativeMove. Запускается только после создания хранилища треков.
	ptzTrackSvc := service.NewPTZTrackService(cameraSvc, trackStore)
	// Трекер двигает камеру в обход API, поэтому авто-возврат должен знать
	// об этих движениях — иначе он уведёт камеру к пресету во время ведения.
	ptzTrackSvc.SetAuto(ptzAutoSvc)
	// И наоборот: пока трекер ведёт цель, авто-возврат камеру не трогает.
	ptzAutoSvc.SetTrack(ptzTrackSvc)
	go ptzTrackSvc.Run(context.Background())

	// Последние решения детектора: что прошло фильтры, что отклонено и
	// почему. Нужны странице статистики — без них «камера видит машину,
	// а события нет» неотличимо от поломки.
	decisionStore := live.NewDecisionStore(300)

	// NATS Detection Subscriber (сохраняет AI детекции в БД)
	// Объявлен заранее: хранилище снимков появится после инициализации MinIO.
	var detSubscriber *natspkg.DetectionSubscriber
	if cfg.NatsURL != "" {
		detSub, err := natspkg.NewDetectionSubscriber(cfg.NatsURL, db)
		if err != nil {
			log.Warn().Err(err).Str("url", cfg.NatsURL).Msg("nats detection subscriber init failed, continuing without")
		} else {
			// Хранилище снимков подключаем после инициализации MinIO (ниже),
			// поэтому создаём подписчик сейчас, а saver добавляем позже.
			defer detSub.Close()
			go func() {
				// Даём MinIO время проинициализироваться, затем стартуем.
				time.Sleep(500 * time.Millisecond)
				if err := detSub.Start(context.Background()); err != nil {
					log.Error().Err(err).Msg("nats detection subscriber failed")
				}
			}()
			detSubscriber = detSub
			// Живые рамки кадра: наложение в просмотре рисуется по ним.
			detSubscriber.WithTracks(trackStore)
			detSubscriber.WithDecisions(decisionStore)
			detSubscriber.WithHeatmap(heatmapCollector)
		}
	}

	// Camera scanner
	//
	// Сканеру даём доступ к списку камер, чтобы он помечал уже заведённые
	// устройства. Без этого оператор видит одну и ту же камеру как новую
	// при каждом сканировании и может добавить её второй раз — а это
	// создаёт дубль и лишнюю RTSP-сессию к камере.
	scanner := service.NewCameraScanner().
		WithKnownCameras(func(ctx context.Context) ([]domain.Camera, error) {
			return cameraRepo.List(ctx)
		})

	// MinIO — архив видеозаписей. Не критичен для работы: если хранилище
	// недоступно, сервис стартует и продолжает отдавать live-потоки, а
	// снимки и записи уходят на локальный диск (см. StorageService).
	//
	// Пустой адрес означает, что S3 в этой установке не используется. Тогда
	// клиента не создаём вовсе: попытка подключиться к localhost:9000 дала
	// бы ошибку в журнале при каждом старте, которая выглядела бы как сбой
	// исправного сервера.
	var videoRepo *miniorepo.VideoRepo
	if cfg.MinioEndpoint == "" {
		log.Info().Msg("MinIO не настроен: снимки и записи сохраняются на локальный диск")
	} else {
		videoRepo, err = miniorepo.NewVideoRepo(
			cfg.MinioEndpoint, cfg.MinioPublicEndpoint,
			cfg.MinioAccessKey, cfg.MinioSecretKey, cfg.MinioBucket, cfg.MinioUseSSL,
		)
		if err != nil {
			log.Warn().Err(err).
				Str("endpoint", cfg.MinioEndpoint).
				Msg("minio init failed, снимки и записи будут сохраняться на локальный диск")
			videoRepo = nil
		}
	}

	// Хранилище снимков и записей: работает поверх MinIO или локального диска
	// в зависимости от настроек сервера.
	storageSvc := service.NewStorageService(detectionSettingsRepo, videoRepo)
	if detSubscriber != nil {
		detSubscriber.WithStorage(storageSvc)
	}

	// Планы помещений: схемы этажей с расстановкой устройств.
	//
	// Создаётся здесь, а не рядом с СКУД, потому что для подложек нужно
	// хранилище: схемы лежат в MinIO или на диске рядом с фотографиями
	// владельцев, и путь к ним ведёт через службу хранения.
	//
	// Состояние устройств подставляется при чтении плана, а не хранится:
	// оно меняется каждую минуту, и устаревшее значение хуже отсутствующего —
	// оператор примет его за текущее.
	acsPlanSvc := service.NewACSPlanService(acsPlanRepo, storageSvc, cameraRepo, acsRepo, acsCardRepo).
		WithACS(acsSvc)

	// Коммутаторы: питание портов и мониторинг.
	//
	// Опрашиваются фоново, а не по запросу страницы: состояние портов нужно
	// и без открытого интерфейса — по нему видно, пропала камера вместе с
	// питанием или осталась без связи. Ответ устройства занимает секунды,
	// и запрашивать его при каждом открытии страницы означало бы держать
	// оператора в ожидании.
	switchRepo := postgres.NewSwitchRepo(db)
	switchSvc := service.NewSwitchService(switchRepo, "", 0)

	// Видеорегистраторы: чужие DVR/NVR/HVR со своими каналами и архивом.
	//
	// Опрашиваются фоново, как и коммутаторы: каналы на регистраторе меняет
	// человек у устройства, а не наш интерфейс, и узнать об этом можно только
	// опросом.
	dvrRepo := postgres.NewRecorderRepo(db)
	dvrSvc := service.NewDVRService(dvrRepo, cameraSvc)

	// Доступ к камерам по их собственным протоколам.
	//
	// Способ обращения выбирается по производителю и проверяется опросом:
	// для Hikvision — фирменный ISAPI, для остальных — общий ONVIF.
	// Выбор не догадка: на камерах парка Hikvision ONVIF не отвечает без
	// отдельной настройки, а ISAPI работает сразу.
	cameraAPISvc := service.NewCameraAPIService(cameraRepo)
	// Прошивки камер OpenIPC: штатный апдейтер sysupgrade по SSH и
	// хранилище загруженных нами образов на сервере.
	cameraFirmwareSvc := service.NewCameraFirmwareService(cameraRepo)
	// Резервные копии настроек камер — перед обновлением прошивки.
	cameraBackupSvc := service.NewCameraBackupService(cameraRepo)

	// Распознавание лиц и автомобильных номеров: справочники сопоставляются
	// с событиями, результат попадает в detection_events и в триггер записи.
	recognitionRepo := postgres.NewRecognitionRepo(db)
	recognitionSvc := service.NewRecognitionService(recognitionRepo)
	// Голосовая галерея картотеки: тот же справочник known_faces, но
	// сравнение -- по голосовым сэмплам. Порог читается из окружения:
	// он калибруется на живых записях, и вписывать догадку в код нельзя.
	voiceThreshold := 0.4
	if raw := strings.TrimSpace(os.Getenv("VOICE_MATCH_THRESHOLD")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			voiceThreshold = v
		}
	}
	voiceSvc := service.NewVoiceService(recognitionRepo, voiceThreshold)
	if detSubscriber != nil {
		detSubscriber.WithRecognition(recognitionSvc)
		// Подписывать речь говорящим должен тот же подписчик, что пишет
		// audio_events: иначе подпись и событие разошлись бы во времени.
		// Выключенная надстройка оставляет речь без подписи, как в апстриме.
		if handlers.VoiceRegistryEnabledFromEnv() {
			detSubscriber.WithVoiceMatcher(voiceSvc)
		}
		// Атрибуты машины (марка, цвет, ракурс, год) принимаются по
		// настройке со страницы распознавания: событие с номером приходит
		// часто, поэтому ответ кэшируется в адаптере.
		vehicleAdapter := newVehicleAttributePolicyAdapter(recognitionRepo, detectionSettingsRepo)
		detSubscriber.WithVehicleAttributes(vehicleAdapter)
		// Та же настройка, но по камере: галочка в карточке детекции решает,
		// считать ли атрибуты для этой камеры.
		detSubscriber.WithVehicleCameraAttributes(vehicleAdapter)
		// Камеры с NPU читают номер сами и присылают только текст — марку и
		// цвет для них досчитываем запросом в детектор по снимку события.
		detSubscriber.WithVehicleAnalyzer(natspkg.NewNATSVehicleAnalyzer(detSubscriber.Conn()))
	}

	// Запись видео: ffmpeg пишет сегменты, менеджер собирает клипы по событиям.
	recorderSvc := service.NewRecorderService(cfg.RecordBufferDir, storageSvc)
	recordingMgr := service.NewRecordingManager(detectionSettingsRepo, recorderSvc, storageSvc, cameraSvc).
		// Рамки детектора нужны записи по событию: клип заканчивается, когда
		// объект-триггер уходит из кадра, а не только по таймеру.
		WithTracks(trackStore)

	// Уведомления о событиях (Telegram). Журнал отправок ведёт свой репозиторий:
	// по нему видно, дошло ли сообщение, и по нему же отсекаются повторы.
	notificationRepo := postgres.NewNotificationRepo(db)
	// Внешний адрес нужен для ссылки «открыть в архиве»: из мессенджера
	// оператор приходит браузером, и локальный адрес ему не поможет.
	notifier := notify.NewService(detectionSettingsRepo, storageSvc, notificationRepo).
		WithPublicURL(cfg.PublicURL)

	// Push в мобильное приложение. Ключ Firebase читается из файла, путь
	// задаётся переменной FCM_CREDENTIALS_FILE; файла нет — канал просто
	// выключен, и установка работает без него.
	fcmClient, fcmErr := notify.LoadFCM(cfg.FCMCredentialsFile)
	if fcmErr != nil {
		log.Warn().Err(fcmErr).Msg("push-уведомления в приложение недоступны")
	}
	notifier.WithPush(fcmClient, postgres.NewPushTokenRepo(db))
	if fcmClient != nil {
		log.Info().Str("project", fcmClient.ProjectID()).
			Msg("push-уведомления в мобильное приложение включены")
	}

	// Подписки на события для внешних систем (умный дом, мобильное приложение).
	// Заведены отдельно от уведомлений: здесь получателем выступает программа,
	// и полезный груз — описание события, а не текст для человека.
	webhookSvc := service.NewWebhookService(postgres.NewWebhookRepo(db))

	// Звук нужен и MQTT-шине (состояния переключателей), поэтому репозиторий
	// создаётся здесь, а не рядом с аудиосервисом ниже: порядок объявлений
	// в main не должен влиять на доступность настройки.
	audioRepo := postgres.NewAudioRepo(db)

	// MQTT-шина для умного дома и внешних автоматизаций. Пустой адрес
	// выключает её целиком: установка без брокера работает как раньше.
	var (
		mqttBridge *mqtt.Bridge
		mqttCancel context.CancelFunc
		mqttDone   chan struct{}
	)
	if cfg.MQTTURL != "" {
		mqttOpts := mqtt.Options{
			URL:            cfg.MQTTURL,
			TopicPrefix:    cfg.MQTTTopicPrefix,
			ClientID:       cfg.MQTTClientID,
			ControlEnabled: cfg.MQTTControlEnabled,
			AccessEnabled:  cfg.MQTTAccessEnabled,
			StatsInterval:  time.Duration(cfg.MQTTStatsInterval) * time.Second,
			AudioOffDelay:  time.Duration(cfg.MQTTAudioOffDelay) * time.Second,
			EventTTL:       time.Duration(cfg.MQTTEventTTL) * time.Second,
		}
		mqttClient := mqtt.NewClient(mqttOpts)
		mqttBridge = mqtt.NewBridge(mqttClient, mqttOpts, mqtt.Deps{
			Hub:     liveHub,
			Tracks:  trackStore,
			Cameras: mqttCameraSource{repo: cameraRepo},
			Control: mqttControlSink{
				det: detectionSettingsRepo, audio: audioRepo, cams: cameraRepo,
				ptz: cameraSvc, track: ptzTrackSvc, auto: ptzAutoSvc,
			},
			History: mqttEventHistory{db: db},
			Stats: mqttStatsSource{
				reader:  sysinfo.NewReader(cfg.RecordBufferDir),
				dropped: mqttClient.Dropped,
			},
			Sub: mqttClient,
		})
		// После переподключения брокер мог потерять retained-состояние:
		// мост публикует статусы, счётчики и активные звуки заново.
		mqttClient.OnConnect(func() { go mqttBridge.RepublishState() })

		var mqttCtx context.Context
		mqttCtx, mqttCancel = context.WithCancel(context.Background())
		mqttDone = make(chan struct{})
		go func() {
			defer close(mqttDone)
			if err := mqttClient.Run(mqttCtx); err != nil {
				log.Warn().Err(err).Msg("MQTT-шина недоступна")
			}
		}()
		go mqttBridge.Run(mqttCtx)
		log.Info().Str("prefix", cfg.MQTTTopicPrefix).Msg("MQTT-шина включена")
	}

	// Агент управления хостом: через него меняются часовой пояс и сеть.
	// Сам бэкенд системных прав не имеет — изменения выполняет служба
	// на хосте, а здесь только клиент к её сокету.
	hostAgent := hostagent.New(cfg.HostAgentSocket)

	// Пояс уточняем у агента: он читает его у самой системы, а файл
	// в контейнере может быть устаревшим (система заменяет файл целиком,
	// и контейнер продолжает видеть прежний inode).
	{
		tzCtx, tzCancel := context.WithTimeout(context.Background(), 10*time.Second)
		hostH := handlers.NewHostHandler(hostAgent)
		if err := hostH.LoadTimezoneFromAgent(tzCtx); err != nil {
			log.Warn().Err(err).Msg("не удалось уточнить часовой пояс у агента")
		} else {
			log.Info().Str("timezone", handlers.ActiveTimezone()).Msg("часовой пояс уточнён")
		}
		tzCancel()
	}

	recordingMgr.OnSaved(func(clip service.SavedClip) {
		// Границы записи берём из SavedClip, а не из «событие ± половина»:
		// клип склеен из целых сегментов, и его реальное начало почти всегда
		// не совпадает с событием минус пребуфер. На этих границах стоит вся
		// шкала времени архива и наложение детекций — ошибка тут сдвигает их
		// относительно видео целиком.
		clipEnd := clip.StartTime.Add(time.Duration(clip.DurationSec) * time.Second)
		recordingID := uuid.New()
		// Массив триггеров: клип по событию «человек с лицом и номером»
		// объясняется тремя причинами сразу, и журнал записей показывает их все.
		// trigger_type хранит только главную — её читают уведомления, вебхуки
		// и старые клиенты.
		triggersJSON, _ := json.Marshal(clip.Triggers)
		if _, err := db.Exec(context.Background(), `
			INSERT INTO recordings (id, camera_id, start_time, end_time, file_path, file_size,
			                        resolution, codec, event_triggered, trigger_type, trigger_detail, triggers)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $11, $9, $10, $12)`,
			recordingID, clip.CameraID,
			clip.StartTime, clipEnd,
			clip.Path, clip.Size, clip.Resolution, clip.Codec,
			triggerTypeOrDefault(clip.TriggerType), clip.TriggerDetail,
			// event_triggered — «запись вызвана событием». У фрагмента
			// непрерывной записи это не так, и архив не должен помечать его
			// как реакцию на тревогу.
			//
			// Порядок аргументов должен совпадать с нумерацией в VALUES:
			// $11 — признак события, $12 — массив триггеров. Перепутанные
			// места дают «invalid input syntax for type boolean» на JSON,
			// и запись не сохраняется вовсе.
			clip.TriggerType != domain.TriggerAlways, triggersJSON); err != nil {
			log.Error().Err(err).Str("camera_id", clip.CameraID.String()[:8]).
				Msg("не удалось сохранить запись в БД")
			return
		}
		// Клип, снятый по событию СКУД, связываем с этим событием: иначе в
		// журнале доступа не будет ссылки на запись.
		if clip.TriggerType == domain.TriggerACS {
			acsSvc.AttachClipToEvent(clip.CameraID, clip.Path, clip.EventTime, recordingID)
		}
		// Клип готов — если его ждало уведомление, отправляем вместе с видео.
		// Фрагменты непрерывной записи к уведомлениям не привязываем: они
		// пишутся по расписанию, а не по событию, и «клип к тревоге» из
		// случайного пятиминутного куска был бы обманом.
		if clip.TriggerType != domain.TriggerAlways {
			notifier.AttachClip(clip.CameraID, clip.EventTime, clip.Path)
		}
		// Только клип, снятый по детекции: непрерывная запись и съёмка
		// по СКУД не являются клипом события, и их end_time закрыл бы
		// событие неверным временем.
		if mqttBridge != nil && clip.TriggerType != domain.TriggerAlways && clip.TriggerType != domain.TriggerACS {
			mqttBridge.OnClipSaved(clip.CameraID, clip.EventTime, clip.StartTime, clipEnd)
		}
	})
	// Сохранённые поиски: «сообщи, если появится красная машина».
	// Сервис держит список в кэше и перечитывает его раз в 15 секунд,
	// поэтому проверка на каждом событии почти ничего не стоит.
	savedSearchSvc := service.NewSavedSearchService(db)

	// Задачи наблюдения: «сообщи мне, когда увидишь номер 132». Доставка
	// идёт по адресу из задачи, а не в общий канал, поэтому здесь же
	// подключается доставщик.
	watchSvc := watcher.NewService(db).WithDeliverer(watchDeliverer{notifier: notifier})

	if detSubscriber != nil {
		detSubscriber.WithRecording(recordingMgr)
		detSubscriber.WithNotifier(notifierAdapter{svc: notifier})
		detSubscriber.WithWebhooks(webhookSvc)
		if mqttBridge != nil {
			detSubscriber.WithMQTT(mqttBridge)
		}
		// Тревога должна появиться на стене в момент события, а не при
		// следующем обновлении страницы.
		detSubscriber.WithLive(liveHub)
		detSubscriber.WithSavedSearch(service.SavedSearchAdapter{Service: savedSearchSvc})
		// Задачи наблюдения проверяются на том же событии, что и поиски.
		detSubscriber.WithWatch(watchAdapter{svc: watchSvc})
	}

	// Съёмка по событиям доступа: подключаем камеры, хранилище и запись.
	// Делается здесь, потому что запись видео инициализируется позже СКУД.
	acsSvc.WithCapture(cameraSvc, storageSvc, recorderSvc, recordingMgr)

	// Обновление прошивок контроллеров СКУД по OTA.
	firmwareSvc := service.NewFirmwareService(acsSvc)

	// При старте подбираем закрытые и удаляем битые остатки прошлой архивации.
	recordingMgr.FlushArchive(context.Background())

	recCtx, cancelRec := context.WithCancel(context.Background())
	recDone := make(chan struct{})
	// Фоновый цикл записи: синхронизирует режимы и чистит буфер сегментов.
	go func() {
		defer close(recDone)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-recCtx.Done():
				return
			case <-ticker.C:
				recordingMgr.Sync(recCtx)
				// Непрерывная запись: запускаем/останавливаем ffmpeg и забираем
				// готовые фрагменты в архив. Отдельно от Sync: там пребуфер
				// событий, здесь — архив целиком.
				recordingMgr.ArchiveContinuous(recCtx)
				recorderSvc.PruneBuffer()
			}
		}
	}()

	// Автоочистка архива по глубине хранения из настроек сервера.
	// Запускается редко: удаление старых файлов не требует частых проходов.
	retentionSvc := service.NewRetentionService(storageSvc, postgres.NewRetentionRepo(db))
	// Проверка свободного места — отдельно и часто. Глубина хранения не
	// защищает от заполнения диска: 07.12.2026 раздел был забит за сутки,
	// и Postgres перестал запускаться. Пяти минут хватает, чтобы не дать
	// диску кончиться между часовыми проходами.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		time.Sleep(2 * time.Minute)
		for {
			if cfg, err := detectionSettingsRepo.GetServerSettings(context.Background()); err == nil {
				if n, freed := retentionSvc.CheckDisk(context.Background(), cfg); n > 0 {
					log.Warn().Int("deleted", n).Int64("freed_bytes", freed).
						Msg("архив переполнил диск: старые записи удалены")
				}
			}
			<-ticker.C
		}
	}()
	go func() {
		// Первый проход через минуту после старта, дальше раз в час.
		time.Sleep(time.Minute)
		for {
			if cfg, err := detectionSettingsRepo.GetServerSettings(context.Background()); err == nil {
				if n, freed := retentionSvc.RunOnce(context.Background(), cfg); n > 0 {
					log.Info().Int("deleted", n).Int64("freed_bytes", freed).
						Msg("автоочистка архива завершена")
				}
			}
			time.Sleep(time.Hour)
		}
	}()

	// Звук с камер: камеры отдают G.711, а браузеры его в HLS не воспроизводят.
	// Перекодирование в AAC поручаем самому go2rtc: он умеет запускать ffmpeg
	// источником потока (см. audio_service.go) — отдельные процессы и
	// публикация обратно в медиасервер больше не нужны.
	audioSvc := service.NewAudioService(cfg.Go2rtcAPI, cfg.Go2rtcRTSP, cfg.AudioClipDir).
		WithPathRegistrar(cameraSvc.AddPublisherPath)
	go func() {
		// Первый проход с задержкой: потоки камер в go2rtc добавляются
		// не мгновенно, до этого момента звуковой дорожки ещё нет.
		time.Sleep(20 * time.Second)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			syncAudio(audioSvc, audioRepo, cameraSvc)
		}
	}()

	// Восстанавливаем потоки камер: go2rtc хранит их в файле конфигурации,
	// но после смены адреса камеры в базе поток нужно перерегистрировать.
	cameraSvc.RestoreStreams(context.Background())

	// Монитор доступности камер: обновляет status в БД и восстанавливает
	// потерянные потоки.
	statusMonitor := service.NewCameraStatusMonitor(cameraRepo, go2rtcAPI).
		WithRestore(cameraSvc.RegisterStreams)
	go statusMonitor.Start(context.Background())

	// Приём событий от бортовой детекции камер.
	//
	// Источники (ONVIF PullPoint, Hikvision ISAPI, WebSocket OpenIPC)
	// нормализуют событие и публикуют его в ту же шину, что и ai-detector.
	// Поэтому архив, снимки, уведомления, вебхуки и поток тревог для
	// операторов работают без отдельной ветки логики.
	//
	// Отдельное подключение к NATS, а не переиспользование подписчика:
	// подписчик создаёт соединение для чтения, и держать на нём ещё один
	// поток публикации значило бы связывать независимые части.
	if cfg.NatsURL != "" {
		evNC, evErr := nats.Connect(cfg.NatsURL)
		if evErr != nil {
			log.Warn().Err(evErr).Str("url", cfg.NatsURL).
				Msg("камерные события недоступны: нет связи с NATS")
		} else {
			defer evNC.Close()
			// Источник решения «кто читает номера» — настройки детекции:
			// на камере с NPU чтение идёт на ней, иначе на нашем сервере.
			cameraEvents := cameraevents.NewManager(cameraRepo, natsEventPublisher{conn: evNC}).
				WithPlateSource(detectionSettingsRepo)
			go cameraEvents.Start(context.Background())
		}
	}

	// Мониторинг здоровья камер OpenIPC: раз в минуту читает /metrics и
	// /api/v1/sources у Majestic, чтобы показать загрузку, память и
	// состояние видео-потоков прямо в интерфейсе.
	healthSvc := service.NewCameraHealthService(cameraRepo)
	go healthSvc.Start(context.Background())

	// Управление камерами через HTTP API прошивки (вместо SSH):
	// настройки видео, изображения, ночного режима, OSD и перезапуск.
	settingsSvc := service.NewCameraSettingsService(cameraRepo)

	// Настройки по схеме самой камеры: состав полей и их границы
	// приходят с устройства. Нужно потому, что схемы в парке разные —
	// у одной камеры 106 полей, у другой 236, и наборы разделов
	// тоже отличаются.
	schemaSettingsSvc := service.NewSchemaSettingsService(settingsSvc)

	// Профили изображения: наборы настроек под условия съёмки.
	//
	// Профиль — набор ПОЖЕЛАНИЙ, а не готовый список ключей: проверено,
	// что у 192.168.1.48 шесть ключей `isp`, а у 192.168.1.41 — двадцать
	// шесть, поэтому применяется только то, что камера умеет.
	imageProfileSvc := service.NewImageProfileService(
		schemaSettingsSvc, postgres.NewImageProfileRepo(db)).
		// Источник камер нужен, чтобы узнать производителя: профили задают
		// ключи `isp.*`, которых на камерах других производителей нет,
		// и на них раздел надо не показать, а закрыть с причиной.
		WithCameras(cameraRepo)

	// Мониторинг состояния сервера и камер: пропавшие камеры, перегрузка
	// процессора, нехватка памяти, заполненный диск, перегрев, видеокарта.
	//
	// Отдельная служба, а не часть уведомлений: здесь решается, о чём
	// стоит сообщать (пороги, выдержка, антидребезг), а доставкой
	// занимается notify.
	//
	// Каталог для проверки места берём там, где лежит архив: именно его
	// заполнение прекратит запись, а не заполнение корня контейнера.
	systemReader := sysinfo.NewReader(cfg.RecordBufferDir)
	// Шина событий подключена к мониторингу: переходы «на связи ↔ пропала»
	// уходят клиентам сразу, а не после следующего опроса списка камер.
	systemMonitor := monitor.NewMonitor(
		monitor.NewCameraRepoSource(cameraRepo),
		monitor.NewSettingsProvider(detectionSettingsRepo),
		monitor.NewSystemReaderAdapter(systemReader),
		monitor.NewHardwareAdapter(hostAgent),
		monitor.NewNotifierAdapter(notifier),
	).WithACS(monitor.NewACSRepoSource(acsRepo)).WithLive(liveHub)
	go systemMonitor.Start(context.Background())

	// Превью камер: одиночный кадр по HTTP вместо видеопотока.
	previewSvc := service.NewCameraPreviewService(cameraRepo)

	// Приём логов с камер по syslog.
	//
	// Причина, по которой это нужно: лог в самой камере живёт в оперативной
	// памяти и затирается по кругу. Когда камера виснет и её перезагружают,
	// объяснение пропадает вместе с буфером — а именно оно и нужно, чтобы
	// понять причину. Приёмник уводит логи на сервер, где они переживут
	// и перезагрузку, и саму камеру.
	logRepo := postgres.NewCameraLogRepo(db)
	logSvc := service.NewCameraLogService(logRepo, cameraSvc, cfg.SyslogAdvertise)
	syslogSrv := service.NewSyslogServer(cfg.SyslogListen, logRepo, logRepo)

	// Запускаем приёмник в фоне: если порт занят, сервис продолжает
	// работать без логов, а не отказывается стартовать целиком. Это
	// правильный размен: логи нужны для разбора, но не для основной
	// работы системы.
	go func() {
		if err := syslogSrv.Start(context.Background()); err != nil {
			log.Error().Err(err).Str("addr", cfg.SyslogListen).
				Msg("приём логов не запустился, логи с камер приниматься не будут")
		}
	}()
	defer syslogSrv.Stop()

	// Присмотр за Majestic: следит за стримером на слабых камерах и
	// поднимает его, когда тот падает сам по себе.
	//
	// Зачем это нужно: веб-интерфейс встроен в сам Majestic, поэтому
	// вместе с ним пропадает и страница камеры — остаётся только SSH.
	// Раньше ничто не поднимало упавший процесс, и камера лежала до
	// ручного вмешательства.
	majesticStore := postgres.NewMajesticWatchRepo(db)
	majesticSettings := service.NewMajesticSettingsProvider(detectionSettingsRepo)
	majesticWatcher := service.NewMajesticDeviceWatcher()
	majesticSvc := service.NewMajesticWatchService(
		cameraSvc, majesticStore, majesticSettings, majesticWatcher,
		service.NewMajesticNotifierAdapter(majesticNotifierAdapter{svc: notifier}),
	).WithLogHint(majesticStore)
	go majesticSvc.Start(context.Background())

	// Автоочистка старых логов: они нужны для разбора свежих происшествий,
	// а старая история только занимает место и замедляет поиск.
	go func() {
		// Первый проход через пять минут после старта: раньше чистить
		// нечего, а сервер в это время ещё разбирается со своими делами.
		time.Sleep(5 * time.Minute)
		for {
			if n, err := logRepo.DeleteOlder(context.Background(),
				time.Now().AddDate(0, 0, -cfg.LogRetentionDays)); err == nil && n > 0 {
				log.Info().Int64("deleted", n).Msg("удалены старые логи с камер")
			}
			time.Sleep(6 * time.Hour)
		}
	}()

	// Внешний RTSP-доступ: публикуем потоки камер под адресами
	// /cameras/{N}/streaming/{main|sub}, чтобы сторонние системы брали
	// поток у нас, а не подключались к камерам напрямую. Камеры слабые
	// и ограничивают число сессий, поэтому одно подключение на камеру
	// со стороны go2rtc — это и есть снятие нагрузки.
	//
	// Запускается синхронно и после RestoreStreams: внешние пути читают
	// внутренние, и создавать их раньше не имеет смысла — источник ещё
	// не зарегистрирован. Порядок здесь принципиален.
	externalRTSPSvc := service.NewExternalRTSPService(go2rtcAPI)
	cameraSvc.WithExternalRTSP(externalRTSPSvc)
	externalRTSPSvc.RestoreAll(context.Background(), cameraRepo)

	// SIP-домофония: вызывные панели, видеодомофоны и приложения.
	//
	// Репозиторий создаётся всегда: раздел и его данные есть на любой
	// установке. Сборщик конфигурации — только если каталог конфигурации
	// Asterisk подключён явно (см. ASTERISK_CONFIG_DIR в config.go).
	sipRepo := postgres.NewSipRepo(db)
	var sipBuilder *service.SipConfigBuilder
	var sipStatus service.SipStatusSource
	if cfg.AsteriskConfigDir != "" {
		var reloader service.AsteriskReloader
		// AMI нужен в двух местах: для перезагрузки конфигурации и для
		// состояния регистрации. Создаём один клиент — соединение он
		// открывает на каждый вызов сам, а настройки живут в нём.
		if cfg.AsteriskAMISecret != "" {
			ami := service.NewAMIClient(cfg.AsteriskAMIAddr, cfg.AsteriskAMIUser, cfg.AsteriskAMISecret)
			reloader = ami
			sipStatus = ami
		} else {
			// Без AMI файлы запишутся, но Asterisk о них не узнает.
			// Предупреждаем сразу на старте: иначе это выяснится при
			// первом звонке, когда искать причину уже некогда.
			log.Warn().Msg("AMI-пароль не задан: конфигурация SIP будет записана, но Asterisk подхватит её только после перезапуска")
		}
		sipBuilder = service.NewSipConfigBuilder(sipRepo, cfg.AsteriskConfigDir, cfg.DatabaseURL, reloader, cfg.AsteriskSIPPort)
		// Собираем при старте: данные в базе могли остаться с прошлого
		// запуска, а конфигурация Asterisk живёт в контейнере и при его
		// пересоздании осталась бы прежней.
		if err := sipBuilder.Sync(context.Background()); err != nil {
			log.Error().Err(err).Msg("не удалось собрать конфигурацию SIP при старте")
		}

		// Наблюдение за вызовами: по событиям Asterisk видно, кто кому
		// звонил и чем закончилось. О пропущенных вызовах сообщаем в
		// Telegram и MAX, состоявшиеся пишем в журнал.
		//
		// Нужен не только пароль AMI, но и право читать события звонков
		// (read = call в manager.conf): без него события просто не придут,
		// и наблюдатель молча простоял бы впустую.
		if cfg.AsteriskAMISecret != "" {
			directory := service.NewSipDirectory(sipRepo)
			watcher := service.NewIntercomCallWatcher(
				postgres.NewSipCallRepo(db), directory,
				missedCallNotifierAdapter{svc: notifier},
			).WithClipRecorder(service.NewIntercomClipRecorder(cameraSvc, recorderSvc))

			// Пробуждение приложения перед входящим вызовом.
			//
			// Нужно потому, что прошивка телефона замораживает приложение в фоне,
			// и линия пропадает из списка доступных — звонок на заблокированный
			// телефон обрывается с «нет абонента». Ключа Firebase может не быть
			// (тогда push выключены) — пробуждатель создаётся только когда есть
			// чем отправлять.
			if fcmClient != nil {
				watcher.WithCallWaker(service.NewCallWaker(
					directory, postgres.NewPushTokenRepo(db),
					callPushAdapter{svc: notifier},
				))
			}

			stream := service.NewAMIEventStream(
				cfg.AsteriskAMIAddr, cfg.AsteriskAMIUser, cfg.AsteriskAMISecret,
			)
			go func() {
				if err := watcher.Run(context.Background(), stream); err != nil &&
					!errors.Is(err, context.Canceled) {
					log.Error().Err(err).Msg("наблюдение за вызовами остановлено")
				}
			}()
		}
	}
	// SIP на камерах OpenIPC: состояние и перевод на наш сервер из карточки
	// камеры одной кнопкой (линия в нашей станции + реквизиты в Majestic).
	cameraSIPSvc := service.NewCameraSIPService(cameraRepo, sipRepo, sipBuilder, sipStatus, cfg.AsteriskSIPPort)
	// SD-карта камеры: состояние карты, запись на неё и клипы на карте.
	cameraSDSvc := service.NewCameraSDService(cameraRepo)
	// MCP-сервер внутри камеры OpenIPC: включение и токен из карточки камеры,
	// вызовы инструментов через наш /mcp. Токен хранится в настройках камеры
	// и наружу не отдаётся.
	cameraMCPSvc := service.NewCameraMCPService(cameraRepo)

	// Панель управления показывает загрузку процессора и сети. Читатель
	// здесь свой, а не общий с монитором: обе величины считаются по
	// разнице двух замеров, и общий читатель сдвигал бы замеры монитору.
	statsReader := sysinfo.NewReader(cfg.RecordBufferDir)

	// Разграничение прав: камеры, группы камер и контроллеры СКУД.
	//
	// Права читаются проверками (у каждой свой кеш), а пишутся одним
	// репозиторием: форма выдачи в интерфейсе одна, и запись всех видов
	// доступа идёт одной транзакцией — иначе половина галочек могла бы
	// примениться, а половина нет.
	userAccessRepo := postgres.NewUserAccessRepo(db)
	cameraAccessSvc := service.NewCameraAccessService(userAccessRepo)
	acsUserAccessSvc := service.NewACSUserAccessService(userAccessRepo)

	// Модель поиска по архиву «по смыслу». Живёт в контейнере детектора
	// (там torch и веса CLIP), поэтому бэкенд обращается к ней по NATS.
	//
	// nil — модель недоступна: поиск по описанию выключен, а остальной
	// архив работает как обычно. Это штатный режим установки без
	// AI-детектора.
	var embedder *natspkg.TextEmbedder
	if cfg.NatsURL != "" {
		embed, embedErr := natspkg.NewTextEmbedder(cfg.NatsURL, 8*time.Second)
		if embedErr != nil {
			log.Warn().Err(embedErr).Msg("поиск по смыслу недоступен: нет связи с NATS")
		} else {
			defer embed.Close()
			embedder = embed
		}
	}

	// Вектор говорящего по загруженному звуку: эталон голоса можно
	// записать не только из уже случившейся фразы, но и файлом —
	// голосовым из мессенджера или записью с телефона. Модель в детекторе.
	var voiceEmbedder handlers.VoiceEmbedder
	if cfg.NatsURL != "" {
		sp, spErr := natspkg.NewSpeakerEmbedder(cfg.NatsURL)
		if spErr != nil {
			log.Warn().Err(spErr).Msg("записать эталон голоса из файла не получится: нет связи с NATS")
		} else {
			defer sp.Close()
			voiceEmbedder = sp
		}
	}

	// Вектор лица по снимку. Нужен, когда оператор называет человека,
	// которого система видела раньше: у событий до миграции 063 вектор
	// не сохранён, и его приходится досчитывать в детекторе.
	var faceEmbedder *natspkg.FaceEmbedder
	if cfg.NatsURL != "" {
		fe, feErr := natspkg.NewFaceEmbedder(cfg.NatsURL)
		if feErr != nil {
			log.Warn().Err(feErr).Msg("назвать лицо задним числом не получится: нет связи с NATS")
		} else {
			defer fe.Close()
			faceEmbedder = fe
		}
	}

	// Анализ кадра для датасета лиц: все лица сразу с рамками и качеством.
	// Отдельный клиент от ai.face.embed — тому нужен один вектор, а здесь
	// каждый кадр датасета нужно оценить целиком.
	var faceAnalyzer *natspkg.FaceAnalyzer
	if cfg.NatsURL != "" {
		fa, faErr := natspkg.NewFaceAnalyzer(cfg.NatsURL)
		if faErr != nil {
			log.Warn().Err(faErr).Msg("датасет лиц недоступен: нет связи с NATS")
		} else {
			defer fa.Close()
			faceAnalyzer = fa
		}
	}

	// Голосовой вектор для картотеки: считает детектор, там же CAMPPlus.
	// Отдельный клиент от подписчика аудио: тот только принимает события,
	// а здесь нужен запрос-ответ на ai.voice.embed. Имя отличено от
	// апстримного voiceEmbedder (эталон голоса из файла): это два разных
	// клиента к разным темам NATS, и общее имя дало бы переопределение.
	var voiceCardEmbedder *natspkg.VoiceEmbedder
	if cfg.NatsURL != "" {
		ve, veErr := natspkg.NewVoiceEmbedder(cfg.NatsURL)
		if veErr != nil {
			log.Warn().Err(veErr).Msg("картотека голосов недоступна: нет связи с NATS")
		} else {
			defer ve.Close()
			voiceCardEmbedder = ve
		}
	}

	// Смысловые сохранённые поиски сравнивают вектор кадра с вектором
	// запроса. Модель та же, что считает векторы событий, поэтому
	// подключаем её здесь, когда она уже создана. nil — поиски остаются
	// только по точным признакам.
	if embedder != nil {
		savedSearchSvc.WithEmbedder(embedder)
		// Смысловые задачи наблюдения считают вектор текста той же моделью.
		watchSvc.WithEmbedder(embedder)
	}

	// Разбор запросов к архиву языковой моделью. Она живёт отдельным
	// сервисом с OpenAI-совместимым API (Ollama и подобные): выбор модели
	// зависит от железа, а контракт один. Пустой адрес — модель не
	// настроена, поиск разбирает запрос словарём.
	llmClient := llm.New(llm.Config{
		BaseURL:          cfg.LLMBaseURL,
		Model:            cfg.LLMModel,
		APIKey:           cfg.LLMAPIKey,
		Timeout:          time.Duration(cfg.LLMTimeoutSec) * time.Second,
		CaptionMaxTokens: cfg.CaptionMaxTokens,
	})
	if llmClient != nil {
		log.Info().Str("model", cfg.LLMModel).Msg("разбор запросов к архиву: языковая модель") // Загружаем веса заранее, в фоне: иначе первый поиск оператора
		// ждёт загрузку модели и упирается в таймаут.
		go llmClient.Warm(context.Background())
	} else {
		log.Info().Msg("разбор запросов к архиву: словарь (модель не настроена)")
	}

	// Голосовое общение с системой через Telegram.
	//
	// Бот работает на том же токене, что и уведомления: тревоги и вопросы
	// идут в один чат, и заводить второго бота оператору незачем. Если
	// токен не задан, бот не запускается вовсе — установка без Telegram
	// работает как раньше.
	// Синтез речи объявлен вне блока бота: его же получает страница
	// настроек для кнопки «проверить голосом». Пусто — проверка отправит
	// текст, и страница так и скажет.
	var tgSpeaker telegrambot.Speaker
	// Бот нужен и странице настроек, и чату в мобильном приложении:
	// логика ответа у них общая.
	var tgBot *telegrambot.Bot

	// Синтез речи один на всё приложение: голосовые ответы бота, кнопка
	// «проверить голосом» в настройках и озвучка фраз на динамиках камер.
	// Один клиент NATS вместо отдельных на каждый случай — меньше
	// соединений и одна точка отказа.
	var ttsClient *natspkg.TTS
	if cfg.NatsURL != "" {
		c, ttsErr := natspkg.NewTTS(cfg.NatsURL)
		if ttsErr != nil {
			log.Warn().Err(ttsErr).Msg("синтез речи недоступен: нет связи с NATS")
		} else {
			defer c.Close()
			ttsClient = c
		}
	}
	// Внешний синтез речи (silero-tts, см. каталог silero-tts/): если
	// задан SILERO_TTS_URL, он главнее детекторного. У детекторного
	// v4_ru нет простановки ударений/ё и перевода цифр словами, а на
	// тексте не русскими буквами он молча отдавал пустой звук.
	// Пустая переменная возвращает прежний путь через детектор.
	var extTTS *service.HTTPTTS
	if sileroURL := strings.TrimSpace(os.Getenv("SILERO_TTS_URL")); sileroURL != "" {
		extTTS = service.NewHTTPTTS(sileroURL)
		log.Info().Str("url", sileroURL).Msg("синтез речи: внешний silero-tts")
	}
	if extTTS != nil {
		// Голосовым сообщениям Telegram нужен OGG/Opus — у внешнего
		// сервиса формат задаётся явно, в отличие от детекторного.
		tgSpeaker = extTTS.WithFormat("ogg")
	} else if ttsClient != nil {
		// Озвучка не зависит от Telegram: кнопка «проверить голосом»
		// должна работать и на установке без бота.
		tgSpeaker = ttsAdapter{client: ttsClient}
	}

	if cfg.TelegramBotEnabled {
		// Модель может быть не настроена: тогда бот отвечает готовой
		// сводкой. nil-интерфейс здесь означал бы «модели нет», и именно
		// это мы и передаём.
		var answerer telegrambot.Answerer
		if llmClient != nil {
			answerer = llmClient
		}

		// Распознавание речи живёт в детекторе: там torch, видеокарта и
		// кэш моделей. Нет NATS — бот попросит написать текстом.
		var transcriber telegrambot.Transcriber
		if cfg.NatsURL != "" {
			asrClient, asrErr := natspkg.NewASR(cfg.NatsURL)
			if asrErr != nil {
				log.Warn().Err(asrErr).
					Msg("голосовые сообщения в Telegram недоступны: нет связи с NATS")
			} else {
				defer asrClient.Close()
				transcriber = asrAdapter{client: asrClient}
			}
		}

		// Одно хранилище на сводку и на справочник лиц: второй экземпляр
		// того же репозитория был бы лишним.
		botStore := telegrambot.NewPGStore(db)
		tgBot = telegrambot.New(telegrambot.Config{
			PollTimeout:     cfg.TelegramBotPollTimeout,
			AllowedChats:    cfg.TelegramBotChats,
			MaxVoiceSeconds: cfg.TelegramBotMaxVoiceSec,
		}, detectionSettingsRepo, botStore, transcriber, tgSpeaker, answerer).
			// Задачи наблюдения создаются словами: «сообщи, когда...».
			WithWatch(watchSvc, botStore)
		if llmClient != nil {
			// Модель разбирает фразы, которые не разобрать по словам.
			tgBot.WithWatchPlanner(llmClient)
		}

		// Ссылка на момент события в архиве: без неё найденную запись
		// приходится искать руками, хотя бот уже знает камеру и время.
		tgBot.WithArchiveLink(func(cameraID uuid.UUID, at time.Time) string {
			if strings.TrimSpace(cfg.PublicURL) == "" || cameraID == uuid.Nil {
				return ""
			}
			params := []string{
				"date=" + at.Format("2006-01-02"),
				"cameras=" + cameraID.String(),
				"from_time=" + at.Add(-time.Minute).Format("15:04"),
				"to_time=" + at.Add(2*time.Minute).Format("15:04"),
				"t=" + at.Format("15:04:05"),
			}
			return strings.TrimRight(cfg.PublicURL, "/") + "/recordings?" + strings.Join(params, "&")
		})

		// Записи и снимки по запросу: «пришли видео с курятника».
		// Хранилище знает и локальные пути, и MinIO; описание кадра даёт
		// та же зрячая модель, что пишет подписи событий.
		var captioner telegrambot.Captioner
		if llmClient != nil {
			captioner = llmClient
		}
		tgBot.WithMedia(storageSvc, captioner, cfg.CaptionModel)

		// «Посмотри, что сейчас на гараже» и поворот головы: камера с
		// включённым MCP отвечает своими инструментами, а описание кадра
		// даёт та же зрячая модель, что передана в WithMedia выше.
		tgBot.WithCameraMCP(cameraMCPSvc)

		// Опрос идёт в своей горутине: он не должен ни задерживать старт
		// сервера, ни падать вместе с ошибкой связи.
		botCtx, stopBot := context.WithCancel(context.Background())
		defer stopBot()
		go tgBot.Run(botCtx)
		log.Info().
			Int("allowed_chats", len(cfg.TelegramBotChats)).
			Bool("speech", transcriber != nil).
			Bool("voice_reply", tgSpeaker != nil).
			Bool("model", answerer != nil).
			Msg("Telegram-бот: голосовое общение включено")
	}

	// Озвучка фраз на динамиках камер: текст → речь → обратный аудиоканал.
	//
	// Синтез может отсутствовать (нет ни NATS, ни внешнего silero):
	// сервис тогда создаётся, но на любой запрос отвечает «озвучка
	// недоступна», а интерфейс по признаку Available() не показывает
	// кнопку. Так установка без видеокарты продолжает работать без
	// ложных обещаний.
	var speakSynth service.SpeechSynthesizer
	if extTTS != nil {
		// Камера перекодирует любой файл сама (ffmpeg определяет
		// формат по заголовку), поэтому здесь wav по умолчанию.
		speakSynth = extTTS
	} else if ttsClient != nil {
		speakSynth = ttsAdapter{client: ttsClient}
	}
	speakSvc := service.NewSpeakService(speakSynth, audioSvc).
		// Адрес камеры нужен для обратного канала: звук идёт прямо в
		// камеру по RTSP. Через go2rtc он не доходит — путь принимает
		// публикацию, но сессию к камере не открывает.
		WithCameraURL(func(cameraID uuid.UUID) string {
			url, err := cameraSvc.DirectStreamURL(context.Background(), cameraID)
			if err != nil {
				return ""
			}
			return url
		}).
		// Наличие динамика проверяется по прямому адресу камеры: через
		// go2rtc обратного канала не видно (см. audio_service.go).
		WithSpeakerCheck(func(cameraID uuid.UUID) bool {
			url, err := cameraSvc.DirectStreamURL(context.Background(), cameraID)
			if err != nil || url == "" {
				return false
			}
			return service.SupportsBackchannel(url)
		})
	// Сценарии охраны: задача наблюдения может попросить камеру сказать
	// фразу в момент срабатывания — «уходите, территория под охраной».
	watchSvc.WithSpeaker(func(ctx context.Context, cameraID uuid.UUID, text, voice string) {
		if err := speakSvc.Enqueue(ctx, cameraID, text, voice, 15*time.Second); err != nil {
			log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).
				Msg("озвучка по сценарию не выполнена")
		}
	})

	// Охрана: зоны, режимы и текущее состояние.
	//
	// Сервис держит состояние в памяти: вопрос «эта камера под охраной?»
	// задаётся на каждое событие детекции, а режим меняется редко.
	securitySvc := service.NewSecurityService(postgres.NewSecurityRepo(db))
	if mqttBridge != nil {
		// В Home Assistant режим уходит через MQTT: сервер только публикует
		// состояние, а свет и сирену включают автоматизации HA.
		securitySvc.WithPublisher(mqttBridge.PublishSecurityMode)
	}

	// Внешние сигналы охраны: «открылись ворота», шлейф, событие из HA.	//
	// Сигнал идёт тем же путём, что и детекция: публикуем в
	// cameras.<id>.detection с классом external — дальше его подхватят
	// архив, лента, уведомления, вебхуки и задачи наблюдения. Отдельная
	// ветка означала бы, что половина подписчиков о сигнале не узнает.
	triggerSvc := service.NewTriggerService(db).
		WithRecorder(func(ctx context.Context, cameraID uuid.UUID, at time.Time, pre, post int, detail string) {
			recordingMgr.HandleExternal(ctx, cameraID, at, pre, post, detail)
		}).
		// Кадр в момент сигнала: у внешнего события нет детекции, и без
		// снимка в ленте видно только строку «внешний сигнал». Снимаем
		// с каждой камеры источника.
		WithFrameGrabber(func(ctx context.Context, cameraID uuid.UUID) ([]byte, error) {
			return service.GrabCameraFrame(ctx, cameraSvc, cameraID)
		})
	if cfg.NatsURL != "" {
		triggerNC, ncErr := nats.Connect(cfg.NatsURL, nats.Name("nvr-backend-triggers"))
		if ncErr != nil {
			log.Warn().Err(ncErr).Msg("внешние сигналы: нет связи с NATS")
		} else {
			defer triggerNC.Close()
			triggerSvc.WithPublisher(func(cameraID uuid.UUID, payload []byte) {
				if err := triggerNC.Publish(fmt.Sprintf("cameras.%s.detection", cameraID), payload); err != nil {
					log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).
						Msg("внешний сигнал: публикация события не удалась")
				}
			})
		}
	}

	// Правила охраны: при событии в зоне и активном режиме выполнить
	// действия — запись, озвучка, уведомление, пресет PTZ.
	//
	// Движок висит на том же событии, что и задачи наблюдения: разбор
	// события уже сделан, и второй раз его повторять ради правил незачем.
	securityRules := service.NewSecurityRuleEngine(db, securitySvc).
		WithActions(speakSvc, recordingMgr, func(ctx context.Context, cameraID uuid.UUID, preset string) error {
			// Fallback, а не прямой GotoPreset: у части камер токен пресета
			// в настройках не совпадает с тем, который камера принимает
			// (см. camera_service.go), и правило должно всё равно сработать.
			_, err := cameraSvc.PTZGotoPresetFallback(ctx, cameraID, preset)
			return err
		}, notifier).
		// Открытие двери по правилу (например, свой номер у ворот): тот же
		// путь, что и кнопка «Открыть» в интерфейсе, — журнал СКУД получит
		// запись об этом открытии.
		WithDoorOpener(acsSvc.OpenDoor).
		// Действия с реле ворот и другими сущностями Home Assistant:
		// адрес и долгосрочный токен задаются в настройках сервера.
		WithHomeAssistant(service.NewHomeAssistantService(db).CallService)
	if detSubscriber != nil {
		detSubscriber.WithSecurity(securityRules)
	}
	// События доступа тоже идут в правила: проход по чужой карте — повод
	// для действий независимо от того, видит ли камера человека.
	acsSvc.WithRuleObserver(securityRules.ObserveACS)

	// Расписание охраны: включает режим по времени суток.
	//
	// Отдельная горутина на минуту, а не разовое переключение: сервер
	// может быть выключен в момент смены режима, а после включения режим
	// обязан соответствовать текущему времени, а не тому, что остался
	// в базе с вечера.
	securityScheduler := service.NewSecurityScheduler(postgres.NewSecurityRepo(db), securitySvc)
	go securityScheduler.Run(context.Background())

	// Описания событий зрячей моделью. Очередь и фоновый обработчик живут
	// в пакете caption: событие не должно ждать видеокарту, а при пике
	// лишние подписи лучше потерять, чем задержать детекцию.
	var captionClient *caption.Client
	if cfg.CaptionEnabled && llmClient != nil {
		captionClient = caption.New(llmClient, db, caption.Config{Model: cfg.CaptionModel})
		// Подпись приходит позже тревоги: клиенты узнают о ней отдельным
		// событием потока и дописывают его в уже показанную карточку.
		captionClient.WithPublisher(liveHub)
		// Снимок для дозаполнения берём из хранилища: в памяти его уже нет,
		// а пути в базе указывают и на локальный диск, и на S3.
		if storageSvc != nil {
			captionClient.WithSnapshotLoader(func(ctx context.Context, path string) ([]byte, error) {
				data, _, err := storageSvc.ReadStoredFile(ctx, path)
				return data, err
			})
			// Дозаполнение подписей: пока модель молчала (например, считала
			// на процессоре и упиралась в таймаут), события остались без
			// описаний. Задним числом их никто не пересчитывал, и в журнале
			// висели кадры с пустой подписью.
			//
			// Первые проходы идут подряд: после простоя накапливаются часы
			// истории, и ждать полчаса на каждую порцию незачем. Дальше —
			// редкий добор, чтобы не занимать очередь живым событиям.
			go func() {
				time.Sleep(2 * time.Minute)
				for i := 0; i < 3; i++ {
					if n, err := captionClient.Backfill(context.Background(), 12*time.Hour, 12); err != nil {
						log.Warn().Err(err).Msg("дозаполнение подписей не удалось")
					} else if n > 0 {
						log.Info().Int("queued", n).Msg("подписи событий: дозаполнение")
					}
					time.Sleep(time.Minute)
				}
				for {
					n, err := captionClient.Backfill(context.Background(), 12*time.Hour, 8)
					switch {
					case err != nil:
						log.Warn().Err(err).Msg("дозаполнение подписей не удалось")
					case n > 0:
						log.Info().Int("queued", n).Msg("подписи событий: дозаполнение")
					}
					time.Sleep(30 * time.Minute)
				}
			}()
		}
		if detSubscriber != nil {
			detSubscriber.WithCaptioning(captionClient)
		}
	} else if cfg.CaptionEnabled {
		log.Warn().Msg("подписи событий выключены: не задан AI_LLM_BASE_URL")
	}

	// Инициализация роутера
	// Состояние очереди подписей отдаём в списке событий: когда модель
	// занята, описаний нет, и оператор должен видеть причину.
	var captionStats func() domain.CaptionQueueStatus
	if captionClient != nil {
		captionStats = func() domain.CaptionQueueStatus {
			st := captionClient.Stats()
			return domain.CaptionQueueStatus{
				Queued:  st.Queued,
				Dropped: st.Dropped,
				Stale:   st.Stale,
				LastMs:  st.LastMs,
				Cooling: st.Cooling,
			}
		}
	}

	// Объявление в локальной сети: клиент находит сервер сам, без набора
	// адреса. Порт — API, а не панели: клиенту нужен API.
	discoverySvc := discovery.New(discovery.Config{
		Instance: cfg.MDNSName,
		Port:     cfg.Port,
		Enabled:  cfg.MDNSEnabled,
	})
	discoverySvc.Start()
	defer discoverySvc.Stop()

	router := api.NewRouter(api.RouterConfig{
		CameraSvc:    cameraSvc,
		PTZAutoSvc:   ptzAutoSvc,
		PTZTrackSvc:  ptzTrackSvc,
		CaptionStats: captionStats,
		CameraRepo:   cameraRepo,
		EventSvc:     eventSvc,
		// Разграничение прав: кому какие камеры и контроллеры СКУД видно,
		// и выдача этих прав из интерфейса.
		//
		// Сервисы проверки держат короткий кеш — проверка стоит на каждом
		// запросе к списку и к потоку, и обращение к базе на каждый кадр
		// было бы лишним. Запись идёт через отдельный сервис: она меняет
		// оба вида доступа одной транзакцией.
		CameraAccessSvc:   cameraAccessSvc,
		ACSUserAccessSvc:  acsUserAccessSvc,
		AccessGrantSvc:    service.NewAccessGrantService(userAccessRepo, cameraAccessSvc, acsUserAccessSvc),
		ACSSvc:            acsSvc,
		ACSAccessSvc:      acsAccessSvc,
		CardCapture:       cardCapture,
		ACSPlanSvc:        acsPlanSvc,
		LiveHub:           liveHub,
		TrackStore:        trackStore,
		DecisionStore:     decisionStore,
		SwitchSvc:         switchSvc,
		DVRService:        dvrSvc,
		CameraAPISvc:      cameraAPISvc,
		CameraFirmwareSvc: cameraFirmwareSvc,
		CameraSIPSvc:      cameraSIPSvc,
		CameraSDSvc:       cameraSDSvc,
		CameraMCPSvc:      cameraMCPSvc,
		CameraBackupSvc:   cameraBackupSvc,
		FirmwareBaseURL:   cfg.FirmwareBaseURL,
		FirmwareSvc:       firmwareSvc,
		UserRepo:          userRepo,
		JWTSecret:         cfg.JWTSecret,
		WGManager:         wgManager,
		DB:                db,
		// nil допустим: тогда поиск по описанию отвечает «модель недоступна».
		Embedder:          embedder,
		FaceEmbedder:      faceEmbedder,
		FaceAnalyzer:      faceAnalyzer,
		RecognitionSvc:    recognitionSvc,
		VoiceCardEmbedder: voiceCardEmbedder,
		VoiceSvc:          voiceSvc,
		VoiceEmbedder:     voiceEmbedder,
		TelegramSpeaker:   tgSpeaker,
		TelegramBot:       tgBot,
		LLM:               llmClient,
		SavedSearchSvc:    savedSearchSvc,
		WatchSvc:          watchSvc,
		Go2rtcAPI:         cfg.Go2rtcAPI,
		Go2rtcPublicHost:  cfg.Go2rtcPublicHost,
		NatsURL:           cfg.NatsURL,
		Scanner:           scanner,
		VideoRepo:         videoRepo,
		StorageSvc:        storageSvc,
		// Поток, из которого вырезается зона номеров: интерфейс рисует зону
		// по тому же кадру, иначе она сдвигается.
		PlateSourceStream: cfg.PlateSourceStream,
		// Адрес хранилища берём из настройки NVR, а не из публичного:
		// оператору нужен тот адрес, по которому пишет сервер.
		S3Endpoint:        cfg.MinioEndpoint,
		S3StatsURL:        cfg.S3StatsURL,
		S3VolumeMB:        cfg.S3VolumeMB,
		RetentionSvc:      retentionSvc,
		AudioSvc:          audioSvc,
		SpeakSvc:          speakSvc,
		SecuritySvc:       securitySvc,
		TriggerSvc:        triggerSvc,
		SecurityRules:     securityRules,
		SecuritySchedules: securityScheduler,
		HealthSvc:         healthSvc,
		SettingsSvc:       settingsSvc,
		PreviewSvc:        previewSvc,
		ExternalRTSPSvc:   externalRTSPSvc,
		LogsSvc:           logSvc,
		SyslogSrv:         syslogSrv,
		MajesticSvc:       majesticSvc,
		MajesticSettings:  majesticSettings,
		SchemaSettings:    schemaSettingsSvc,
		ImageProfile:      imageProfileSvc,
		// Сервис создан выше — по нему работает страница уведомлений:
		// проверка связи и журнал отправок.
		Notifier:   notifier,
		WebhookSvc: webhookSvc,
		HostAgent:  hostAgent,
		SysReader:  statsReader,
		SIPRepo:    sipRepo,
		SipBuilder: sipBuilder,
		SipStatus:  sipStatus,
		PublicURL:  cfg.PublicURL,
		// Порт WebSocket-транспорта Asterisk: его получает приложение,
		// чтобы зарегистрироваться без ручной настройки.
		AsteriskWSPort: cfg.AsteriskWSPort,
		// Обновление сервера: каталог установки и адрес репозитория.
		// Пустые значения означают «решает агент на хосте».
		InstallDir: cfg.InstallDir, TurnCertsDir: cfg.TurnCertsDir, UpdateRepoURL: cfg.UpdateRepoURL,
		UpdateBranch: cfg.UpdateBranch,
		// Обнаружение в сети: клиенты находят сервер сами, без набора
		// адреса. nil (выключено) — находят только по адресу.
		Discovery: discoverySvc,
	})

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Периодический опрос коммутаторов.
	//
	// Работает всегда, а не только при открытой странице: по состоянию
	// портов видно, пропала камера вместе с питанием или осталась без
	// связи, — и это нужно в момент разбора инцидента, когда страницу ещё
	// никто не открыл.
	pollCtx, stopPolling := context.WithCancel(context.Background())
	defer stopPolling()
	go switchSvc.RunPolling(pollCtx)

	// Тот же цикл для регистраторов: их карточка должна быть свежей и без
	// открытой страницы — по ней видно, идёт ли запись и есть ли диск.
	go dvrSvc.RunPolling(pollCtx)

	go func() {
		log.Info().Int("port", cfg.Port).Msg("server starting")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("server failed")
		}
	}()

	<-quit
	log.Info().Msg("shutting down...")

	// Останавливаем фоновый цикл и штатно завершаем ffmpeg (SIGINT), затем
	// сохраняем закрытые текущие фрагменты до закрытия пула БД и HTTP.
	// Рекордер останавливается раньше MQTT, пока шина ещё может принять
	// публикации о завершении записи.
	cancelRec()
	<-recDone
	recorderSvc.StopAll()
	recordingMgr.FlushArchive(context.Background())

	// MQTT-шина останавливается до сервера: она успевает опубликовать
	// stopped в available, и Home Assistant не ждёт Will-сообщения.
	if mqttCancel != nil {
		mqttCancel()
		// Ждём публикации stopped и штатного отключения: иначе процесс
		// завершится раньше, и подписчик увидит offline из Will-сообщения
		// вместо честного stopped.
		select {
		case <-mqttDone:
		case <-time.After(2 * time.Second):
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("server forced to shutdown")
	}

	log.Info().Msg("server stopped")
}

// natsEventPublisher отправляет камерные события в NATS.
//
// Тонкая обёртка, а не прямой *nats.Conn в менеджере: менеджер проверяется
// без брокера, а замена шины не затрагивает разбор протоколов камер.
type natsEventPublisher struct{ conn *nats.Conn }

func (p natsEventPublisher) Publish(subject string, data []byte) error {
	return p.conn.Publish(subject, data)
}

// syncAudio приводит процессы транскодирования звука в соответствие
// с настройками камер: запускает там, где звук нужен, и останавливает,
// где он выключен или у камеры нет микрофона.
//
// Проверка кодека (ffprobe) выполняется только при ПЕРВОМ запуске камеры,
// а не на каждом проходе: это отдельное подключение к камере, и повторять
// его каждые 30 секунд слишком дорого.
func syncAudio(audioSvc *service.AudioService, repo *postgres.AudioRepo, cameras *service.CameraService) {
	settings, err := repo.ListWithMicrophone(context.Background())
	if err != nil {
		log.Warn().Err(err).Msg("не удалось получить настройки звука")
		return
	}

	// Камеры, которым звук нужен сейчас
	want := make(map[string]bool, len(settings))
	for _, s := range settings {
		want[s.CameraID.String()] = true
	}

	// Останавливаем транскодирование там, где оно больше не нужно
	for _, id := range audioSvc.ActiveCameras() {
		if !want[id.String()] {
			audioSvc.StopTranscode(id)
		}
	}

	for _, s := range settings {
		if audioSvc.IsTranscoding(s.CameraID) {
			continue
		}
		if !s.Transcode {
			// Камера отдаёт Opus или AAC — браузер проиграет звук как есть,
			// перекодировать не нужно (HLS соберёт go2rtc сам).
			continue
		}

		// Проверяем наличие звука в самом пути go2rtc, а не в камере:
		// многие камеры отдают RTSP-аудио только одному клиенту, и
		// параллельное подключение к камере зависает на десятки секунд,
		// ломая заодно и видео. В пути go2rtc дорожка уже есть.
		sourcePath := s.CameraID.String()
		if codec := audioSvc.AudioCodecInPath(sourcePath); codec == "" {
			log.Debug().Str("camera_id", s.CameraID.String()[:8]).
				Msg("в потоке нет звуковой дорожки — звук не запускается")
			continue
		}

		if err := audioSvc.StartTranscode(s.CameraID, sourcePath, ""); err != nil {
			log.Warn().Err(err).Str("camera_id", s.CameraID.String()[:8]).
				Msg("не удалось запустить транскодирование звука")
		}
	}
}

// triggerTypeOrDefault возвращает тип триггера, подставляя 'event' для пустого
// значения. Так запись не останется без причины, даже если триггер не определён.
func triggerTypeOrDefault(t domain.TriggerType) string {
	if t == "" {
		return string(domain.TriggerObject)
	}
	return string(t)
}

// --- MQTT-шина: адаптеры к существующим сервисам ---
//
// Пакет mqtt не знает ни про базу, ни про ONVIF: он принимает интерфейсы,
// а перевод к нашим сервисам живёт здесь, как у watchDeliverer и
// notifierAdapter. Это держит шину проверяемой без живого NVR.

// mqttCameraSource отдаёт камеры для тем и статусов.
type mqttCameraSource struct{ repo *postgres.CameraRepo }

func (a mqttCameraSource) Cameras(ctx context.Context) ([]mqtt.CameraInfo, error) {
	cams, err := a.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mqtt.CameraInfo, 0, len(cams))
	for _, cam := range cams {
		out = append(out, mqtt.CameraInfo{ID: cam.ID, Name: cam.Name, Status: cam.Status})
	}
	return out, nil
}

// mqttControlSink меняет настройки через те же сервисы, что и API:
// переключатели MQTT не должны обходить проверки интерфейса.
type mqttControlSink struct {
	det   *postgres.DetectionSettingsRepo
	audio *postgres.AudioRepo
	cams  *postgres.CameraRepo
	ptz   *service.CameraService
	track *service.PTZTrackService
	auto  *service.PTZAutoService
}

func (a mqttControlSink) CameraSettings(ctx context.Context, id uuid.UUID) (mqtt.CameraSettings, error) {
	// Значения по умолчанию повторяют схему базы (004_detection_settings):
	// без строки настроек камера работает с record_mode=off и
	// save_snapshots=true, а не с нулями Go. Иначе MQTT показывал бы
	// «запись включена» камере, которая ничего не пишет.
	out := mqtt.CameraSettings{SaveSnapshots: true, RecordMode: "off"}
	det, err := a.det.GetIfExists(ctx, id)
	if err != nil {
		return out, err
	}
	if det != nil {
		out.DetectionEnabled = det.Enabled
		out.SaveSnapshots = det.SaveSnapshots
		out.RecordMode = det.RecordMode
		out.ObjectClasses = det.ObjectClasses
	}
	if audio, err := a.audio.GetSettingsIfExists(ctx, id); err == nil && audio != nil {
		out.AudioDetect = audio.DetectAudio
	}
	if cam, err := a.cams.GetByID(ctx, id); err == nil && cam != nil {
		ev := domain.CameraEventsFromSettings(cam.Settings)
		out.MotionEvents = ev.Enabled && ev.Motion
	}
	return out, nil
}

func (a mqttControlSink) SetDetectionEnabled(ctx context.Context, id uuid.UUID, on bool) error {
	_, err := a.det.Update(ctx, id, domain.UpdateDetectionSettingsRequest{Enabled: &on})
	return err
}

func (a mqttControlSink) SetRecordMode(ctx context.Context, id uuid.UUID, mode string) error {
	_, err := a.det.Update(ctx, id, domain.UpdateDetectionSettingsRequest{RecordMode: &mode})
	return err
}

func (a mqttControlSink) SetSaveSnapshots(ctx context.Context, id uuid.UUID, on bool) error {
	_, err := a.det.Update(ctx, id, domain.UpdateDetectionSettingsRequest{SaveSnapshots: &on})
	return err
}

func (a mqttControlSink) SetAudioDetection(ctx context.Context, id uuid.UUID, on bool) error {
	_, err := a.audio.UpdateSettings(ctx, id, domain.UpdateAudioSettingsRequest{DetectAudio: &on})
	return err
}

func (a mqttControlSink) SetMotionEvents(ctx context.Context, id uuid.UUID, on bool) error {
	cam, err := a.cams.GetByID(ctx, id)
	if err != nil {
		return err
	}
	ev := domain.CameraEventsFromSettings(cam.Settings)
	ev.Motion = on
	if on {
		// Иначе motion=true ни на что не влияет: приём событий камеры
		// должен быть включён, и переключатель не должен врать про ON.
		ev.Enabled = true
	}
	return a.cams.UpdateSettingsKey(ctx, id, domain.CameraEventsKey, ev)
}

// markManual повторяет поведение HTTP-пульта: ручное движение сбрасывает
// таймер авто-возврата и временно ставит слежение на паузу.
//
// Без этого MQTT-команда поворота тут же отменялась бы автотрекером или
// возвратом домой, и камера «не слушалась».
func (a mqttControlSink) markManual(id uuid.UUID) {
	if a.auto != nil {
		a.auto.MarkActivity(id)
	}
	if a.track != nil {
		a.track.Pause(id, 2*time.Minute)
	}
}

func (a mqttControlSink) PTZMove(ctx context.Context, id uuid.UUID, pan, tilt, zoom float64, durationMs int) error {
	if err := a.ptz.PTZMove(ctx, id, pan, tilt, zoom, durationMs); err != nil {
		return err
	}
	a.markManual(id)
	return nil
}

func (a mqttControlSink) PTZStop(ctx context.Context, id uuid.UUID) error {
	return a.ptz.PTZStop(ctx, id)
}

func (a mqttControlSink) PTZGotoPreset(ctx context.Context, id uuid.UUID, token string) error {
	if err := a.ptz.PTZGotoPreset(ctx, id, token); err != nil {
		return err
	}
	a.markManual(id)
	return nil
}

func (a mqttControlSink) PTZPresets(ctx context.Context, id uuid.UUID) ([]mqtt.PTZPreset, error) {
	presets, err := a.ptz.PTZPresets(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]mqtt.PTZPreset, 0, len(presets))
	for _, p := range presets {
		out = append(out, mqtt.PTZPreset{Token: p.Token, Name: p.Name})
	}
	return out, nil
}

func (a mqttControlSink) PTZTrackEnabled(ctx context.Context, id uuid.UUID) (bool, error) {
	st, err := a.track.State(ctx, id)
	if err != nil {
		return false, err
	}
	return st.Settings.Enabled, nil
}

func (a mqttControlSink) PTZTrackActive(ctx context.Context, id uuid.UUID) (bool, error) {
	st, err := a.track.State(ctx, id)
	if err != nil {
		return false, err
	}
	return st.Mode == "tracking", nil
}

func (a mqttControlSink) SetPTZTrackEnabled(ctx context.Context, id uuid.UUID, on bool) error {
	st, err := a.track.State(ctx, id)
	if err != nil {
		return err
	}
	settings := st.Settings
	settings.Enabled = on
	_, err = a.track.SetSettings(ctx, id, settings)
	return err
}

// mqttEventHistory читает недавние события и клипы для восстановления
// состояния после перезапуска.
type mqttEventHistory struct{ db *pgxpool.Pool }

func (a mqttEventHistory) RecentEvents(ctx context.Context, since time.Time) ([]mqtt.PastEvent, error) {
	// Клип ищется одним соединением на событие, а не отдельным запросом
	// из Go: после 10 минут активной детекции событий сотни, и N+1
	// запросов заметно тормозили бы старт.
	//
	// event_triggered обязателен: непрерывная запись покрывает событие
	// по времени, но клипом события не является.
	rows, err := a.db.Query(ctx,
		`SELECT e.id, e.camera_id, e.timestamp, r.end_time
		 FROM detection_events e
		 LEFT JOIN LATERAL (
		     SELECT end_time FROM recordings r
		     WHERE r.camera_id = e.camera_id
		       AND r.start_time <= e.timestamp AND r.end_time >= e.timestamp
		       AND r.event_triggered
		       AND (r.trigger_type IS NULL OR r.trigger_type <> 'acs')
		     ORDER BY r.end_time DESC LIMIT 1
		 ) r ON true
		 WHERE e.timestamp >= $1 AND e.object_class <> 'motion'
		 ORDER BY e.timestamp`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mqtt.PastEvent
	for rows.Next() {
		var pe mqtt.PastEvent
		var clipEnd *time.Time
		if err := rows.Scan(&pe.ID, &pe.CameraID, &pe.Time, &clipEnd); err != nil {
			return nil, err
		}
		if clipEnd != nil {
			pe.HasClip = true
			pe.ClipEnd = *clipEnd
		}
		out = append(out, pe)
	}
	return out, rows.Err()
}

// mqttStatsSource собирает Frigate-совместимое подмножество статистики
// из того же читателя, что показывает страница состояния.
type mqttStatsSource struct {
	reader  *sysinfo.Reader
	dropped func() uint64
}

func (a mqttStatsSource) Stats(context.Context) map[string]any {
	s := a.reader.Snapshot()
	dropped := uint64(0)
	if a.dropped != nil {
		dropped = a.dropped()
	}
	return map[string]any{
		"cpu_usages": map[string]any{
			"cpu": s.CPU.Usage, "cores": s.CPU.Cores,
			"load1": s.CPU.Load1, "load5": s.CPU.Load5, "load15": s.CPU.Load15,
		},
		"service": map[string]any{
			"uptime":           s.UptimeSec,
			"dropped_messages": dropped,
			"memory": map[string]any{
				"total_mb": s.Memory.TotalMB, "available_mb": s.Memory.AvailableMB,
				"used_percent": s.Memory.UsedPercent,
			},
			"storage": map[string]any{
				"path": s.Disk.Path, "total_gb": s.Disk.TotalGB,
				"free_gb": s.Disk.FreeGB, "used_percent": s.Disk.UsedPercent,
			},
			"network": map[string]any{
				"interface": s.Network.Interface,
				"rx_mbps":   s.Network.RxMbps, "tx_mbps": s.Network.TxMbps,
			},
		},
		"cameras": map[string]any{},
	}
}
