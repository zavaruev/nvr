/**
 * Типы данных, которые приложение получает от сервера NVR.
 *
 * Описания повторяют ответы REST API (см. docs/API.md в репозитории
 * сервера). Поля необязательные там, где сервер может их не прислать:
 * например, старые камеры не отдают дополнительные потоки.
 */

/** Сохранённый сервер, к которому подключается приложение. */
export interface ServerProfile {
  /** Идентификатор записи на устройстве. Генерируется при добавлении. */
  id: string;
  /** Имя, которое видит пользователь: «Офис», «Дача». */
  name: string;
  /**
   * Базовый адрес без завершающего слэша: `http://192.168.1.10:8080`.
   * Хранится в нормализованном виде, чтобы сборка ссылок была однозначной.
   */
  baseUrl: string;
  /** Логин, сохранённый для этого сервера. */
  username?: string;
}

/** Ответ сервера на успешный вход. */
export interface LoginResult {
  token: string;
  /**
   * Токен продления: по нему сессия продлевается без пароля.
   *
   * Отсутствует, если сервер старой сборки — тогда приложение, как и раньше,
   * входит заново по сохранённому паролю.
   */
  refresh_token?: string;
  /** Unix-время истечения токена в секундах. */
  expires_at: number;
  user: {
    id: string;
    username: string;
    role: string;
    permissions?: Record<string, unknown>;
  };
}

/** Оформление наложения на видео одной камеры (общее для всех клиентов). */
export interface CameraOSD {
  enabled: boolean;
  show_name: boolean;
  show_time: boolean;
  show_boxes: boolean;
  position: 'tl' | 'tr' | 'bl' | 'br' | 'custom';
  x: number;
  y: number;
  size: 'small' | 'normal' | 'large';
}

/** Камера в списке. */
export interface Camera {
  id: string;
  name: string;
  rtsp_url?: string;
  main_stream?: string;
  sub_stream?: string;
  ip?: string;
  mac?: string;
  firmware?: string;
  status: 'online' | 'offline' | 'recording';
  ptz?: boolean;
  /** Номер канала внешнего RTSP-доступа. Может отсутствовать. */
  channel_number?: number;
  hw_info?: Record<string, unknown>;
  settings?: Record<string, unknown>;
  /** Наложение на видео: что показывать и где. */
  osd?: CameraOSD;
  created_at?: string;
  updated_at?: string;
}

/**
 * Адреса потоков камеры.
 *
 * ВАЖНО: поля hls_url, main_hls_url и sub_hls_url сервер отдаёт
 * ОТНОСИТЕЛЬНЫМИ (`/api/v1/...`), поэтому в приложении к ним нужно
 * приклеивать базовый адрес выбранного сервера.
 *
 * Поля webrtc_url и rtsp_url сервер отдаёт с внутренним именем хоста
 * (localhost) — с телефона они не работают, и приложение их не использует.
 */
export interface StreamInfo {
  rtsp_url?: string;
  hls_url?: string;
  webrtc_url?: string;
  status?: string;
  main_hls_url?: string;
  sub_hls_url?: string;
  main_rtsp_url?: string;
  sub_rtsp_url?: string;
  /** Адрес кадра в локальной сети камеры: с телефона недоступен. */
  snapshot_url?: string;
}

/**
 * Состояние звука камеры (ответ /cameras/{id}/audio/status).
 *
 * backchannel — камера принимает звук на динамик: только при этом флаге
 * показываем кнопку «Говорить». Признак приходит с сервера, который сам
 * спрашивает камеру по ONVIF (Require: backchannel) — на телефоне такую
 * проверку делать нечем.
 */
export interface AudioStatus {
  camera_id: string;
  /** Есть ли у камеры микрофон (звук в нашу сторону). */
  available: boolean;
  /** Аудиокодек камеры, например pcm_alaw. */
  codec?: string;
  /** Идёт ли перекодирование на сервере. */
  transcoding?: boolean;
  /** Доступен ли звук в потоке, который сейчас отдаётся клиенту. */
  audio_available?: boolean;
  /** Принимает ли камера звук (есть динамик и обратный канал). */
  backchannel: boolean;
}

/** Одна запись архива. */export interface Recording {
  id: string;
  camera_id: string;
  camera_name?: string;
  start_time: string;
  end_time: string;
  /** Длительность в секундах. */
  duration: number;
  file_path?: string;
  file_size: number;
  /** Кодек файла: h264 воспроизводится везде, hevc — не на всех телефонах. */
  codec?: string;
  resolution?: string;
  trigger_type?: string;
  trigger_detail?: string;
  event_triggered?: boolean;
  /**
   * Ссылка на файл записи. Сервер отдаёт её ОТНОСИТЕЛЬНОЙ намеренно:
   * подписанная ссылка MinIO ломается при доступе с другого адреса.
   */
  url?: string;
}

/** Ответ сервера на запрос списка записей. */
export interface RecordingsPage {
  recordings: Recording[];
  total: number;
  page: number;
  page_size: number;
}

/** Контроллер системы контроля доступа (СКУД). */
export interface AccessController {
  id: string;
  name: string;
  vendor: string;
  ip?: string;
  port?: number;
  /** online | offline — сервер опрашивает контроллер сам. */
  status: string;
}

/** Дверь (точка прохода) контроллера. */
export interface AccessDoor {
  /** Идентификатор двери внутри контроллера: у Z5R это door-1. */
  id: string;
  name?: string;
  /** locked | unlocked — состояние замка на момент запроса. */
  status?: string;
}

/** Событие прохода. */
/**
 * Режим охраны.
 *
 * `system` — встроенный (disarmed, perimeter, full); остальные заводят
 * под объект. `level` определяет, что включат автоматизации в ответ.
 */
export interface SecurityModeInfo {
  code: string;
  name: string;
  level: string;
  system?: boolean;
  zone_ids?: string[];
}

/** Текущее состояние охраны. */
export interface SecurityState {
  mode_code: string;
  changed_at: string;
  changed_by: string;
  reason: string;
}

/** Всё, что нужно экрану охраны: состояние, режимы и число камер в охране. */
export interface SecurityOverview {
  state: SecurityState;
  modes: SecurityModeInfo[];
  armed_camera_ids: string[];
}

/** Запись журнала переключений: кто, когда и почему. */
export interface SecurityLogItem {
  id: number;
  mode_code: string;
  previous: string;
  changed_by: string;
  /** Имя пользователя; пусто для расписания и системы. */
  changed_by_name?: string;
  reason: string;
  changed_at: string;
}

export interface AccessEvent {
  id: string;
  controller_id: string;
  door_id: string;
  /** passage, remote_open, access_denied, door_forced и подобные. */
  event_type: string;
  card_number?: string;
  /** Имя владельца карты, если карта есть в справочнике. */
  card_name?: string;
  timestamp: string;
  /** Снимок или клип, снятые по этому событию (если настроено). */
  media_type?: string;
  recording_id?: string;
}

/** Краткие сведения об абоненте домофонии — то, что нужно для списка. */
export interface SipAccountBrief {
  id: string;
  number: string;
  /** panel — вызывная панель, camera — камера с SIP, monitor — трубка,
   * softphone — приложение. */
  kind: string;
  display_name?: string;
  host?: string;
  /** Состояние регистрации; null — неизвестно (нет связи с Asterisk). */
  registered?: boolean | null;
  /** Имя учётной записи, если линия принадлежит пользователю сервера. */
  username?: string;
}

/** Группа вызова: звонок на её номер поднимает всех участников. */
export interface SipGroupBrief {
  id: string;
  /** Номер группы — то, что набирает телефон, чтобы позвать всех. */
  number: string;
  name: string;
  enabled: boolean;
  members?: Array<{ account_id: string; number: string; display_name?: string }>;
}

/**
 * Запись журнала звонков.
 *
 * Список отдаёт сервер: приложение показывает по нему пропущенные. Хранить
 * историю в телефоне нельзя — у человека может быть несколько устройств, а
 * журнал один, он ведётся на сервере вместе с записью разговоров.
 */
export interface SipCallRecord {
  id: string;
  /** Общий идентификатор всех событий одного вызова из Asterisk. */
  call_id: string;
  started_at: string;
  ended_at?: string | null;
  from_number: string;
  from_name?: string;
  to_number: string;
  to_name?: string;
  /** answered, missed, busy, unavailable — чем закончилась попытка. */
  result: string;
  talk_seconds: number;
  clip_path?: string;
}

/**
 * Настройки камеры, которые лежат в её прошивке.
 *
 * Это не настройки нашего сервера: значения читаются у самой камеры и
 * записываются в неё. Поэтому все поля необязательные — камера может не
 * отдавать часть из них, а патч отправляет только изменённое, чтобы правка
 * строки OSD не перезаписала кодирование.
 */
export interface CameraSettings {
  // Видео: основной и дополнительный потоки.
  main_fps?: number;
  main_bitrate?: number;
  main_size?: string;
  main_codec?: string;
  sub_fps?: number;
  sub_bitrate?: number;
  sub_size?: string;
  sub_enabled?: boolean;

  // Изображение: 0..100, 50 — середина.
  mirror?: boolean;
  flip?: boolean;
  contrast?: number;
  hue?: number;
  saturation?: number;
  luminance?: number;

  // Ночной режим.
  night_mode?: {
    color_to_gray?: boolean;
    /** auto, on, off — управление ИК-фильтром. */
    ir_cut?: string;
    auto_night_delay?: number;
    auto_day_delay?: number;
    /** auto, off и другие режимы компенсации задней засветки. */
    backlight?: string;
  };
  /** disabled, 50hz, 60hz. */
  anti_flicker?: string;

  // OSD (надпись поверх видео).
  osd_enabled?: boolean;
  osd_template?: string;
  osd_size?: string;
  osd_pos_x?: number;
  osd_pos_y?: number;
  osd_bg_alpha?: number;
  osd_outline?: boolean;
}

/** Сведения об устройстве камеры: то, что видно только у неё самой. */
export interface CameraDeviceInfo {
  soc?: string;
  sensor?: string;
  firmware?: string;
  build?: string;
  kernel?: string;
  flash?: string;
}

/** Ответ сервера с настройками камеры. */
export interface CameraSettingsView {
  settings: CameraSettings;
  device?: CameraDeviceInfo;
  /**
   * Настройки только для чтения: сервер не умеет управлять этой моделью.
   * Показывать поля в этом случае можно, а сохранять — нет.
   */
  read_only: boolean;
  read_only_reason?: string;
}

/**
 * Настройки звука камеры.
 *
 * В отличие от настроек прошивки, это настройки сервера: что делать со
 * звуком камеры — включать ли его в плеере, перекодировать ли в AAC,
 * искать ли в нём крик и выстрел.
 */
export interface AudioSettings {
  camera_id: string;
  has_microphone: boolean;
  enabled: boolean;
  /** Громкость по умолчанию, 0..1. */
  volume: number;
  /** auto, g711, opus, aac. */
  source_codec: string;
  transcode: boolean;
  detect_audio: boolean;
  audio_events: string[];
  /** Порог уверенности аудиодетекции, 0..1. */
  audio_threshold: number;
  speaker_enabled: boolean;
  /** g711, aac. */
  speaker_codec: string;
  updated_at: string;
}
