import axios, {
  AxiosInstance,
  AxiosError,
  InternalAxiosRequestConfig,
} from 'axios';
import type {
  AccessController,
  AccessDoor,
  AccessEvent,
  AudioSettings,
  AudioStatus,
  Camera,
  CameraSettings,
  CameraSettingsView,
  LoginResult,
  Recording,
  RecordingsPage,
  SipAccountBrief,
  SipCallRecord,
  SecurityLogItem,
  SecurityOverview,
  SipGroupBrief,
  StreamInfo,
} from '../types';
import type { EventsPage } from '../events';
import { t } from '../i18n';
import type { SipLineInfo } from './sipClient';
import type { AssistantAnswer, WatchProposal } from './assistant';
import type { WatchTask, WatchHit } from './watch';

/**
 * Логин и пароль, сохранённые для автоматического повторного входа.
 *
 * Нужны потому, что токен живёт сутки, а обновить его на сервере нечем:
 * эндпоинта refresh нет. Без этих данных приложение через день требовало
 * удалить сервер и добавить его заново.
 */
/**
 * Найденное событие поиска по архиву.
 *
 * Повторяет ответ `GET /archive/search`, но только нужные телефону поля:
 * рамку, вектор и путь к снимку списку не нужны — снимок берётся по
 * event_id отдельным запросом.
 */
export interface SemanticMatch {
  event_id: string;
  camera_id: string;
  camera_name: string;
  /** Запись, в которой лежит событие. Пусто, если клипа за событием нет. */
  recording_id?: string;
  timestamp: string;
  object_class: string;
  /** Цвет объекта, посчитанный детектором (red, blue, grey…). */
  color?: string;
  /** Косинус сходства с запросом. 0 — событие найдено по словам. */
  score: number;
  /** Совпало по точным признакам: класс, цвет, номер, имя. */
  lexical?: boolean;
  /** Описание кадра зрячей моделью (если подписи включены). */
  caption?: string;
  /** Имя из справочника: человек или владелец номера. */
  matched_name?: string;
}

/** Ответ поиска по архиву: страница найденных событий. */
export interface SemanticSearchPage {
  query: string;
  total: number;
  results: SemanticMatch[];
  /** Чем разобрана фраза: llm или dictionary. */
  parsed_by?: string;
  parsed?: { classes?: string[]; colors?: string[] };
}

/** Запись справочника лиц — для выбора человека в поиске. */
export interface KnownFaceBrief {
  id: string;
  name: string;
  note?: string;
  /** false означает «снимок есть, биометрия не рассчитана». */
  has_embedding?: boolean;
}

/** Запись справочника номеров — для выбора машины в поиске. */
export interface KnownPlateBrief {
  id: string;
  plate: string;
  owner?: string;
  note?: string;
}

export interface ApiCredentials {
  username: string;
  password: string;
}

/**
 * Код ответа сервера «учётная запись заблокирована».
 *
 * Один и тот же код приходит и при входе, и на любой другой запрос: по нему
 * приложение понимает, что показать нужно текст про блокировку, а не
 * «неверный пароль» или «нет прав».
 */
export const ACCOUNT_BLOCKED_CODE = 'account_blocked';

/**
 * Код ответа сервера «этот клиент учётной записи закрыт».
 *
 * Отдельно от блокировки: учётная запись работает, просто ей разрешён
 * другой интерфейс (например, только веб-интерфейс). Служит поводом сказать
 * «пользуйтесь веб-интерфейсом», а не «доступ закрыт».
 */
export const CLIENT_FORBIDDEN_CODE = 'client_forbidden';

/**
 * Достаёт из тела ответа текст отказа по учётной записи.
 *
 * Пустая строка означает «отказа нет». Оба случая — блокировка и закрытый
 * клиент — показываются приложением одним и тем же экраном: продолжать
 * работу нельзя ни там, ни там.
 */
function readBlockedMessage(data: unknown): string {
  if (!data || typeof data !== 'object') return '';
  const body = data as { code?: unknown; error?: unknown };
  const code = String(body.code ?? '');
  if (code !== ACCOUNT_BLOCKED_CODE && code !== CLIENT_FORBIDDEN_CODE) return '';
  const message = String(body.error ?? '');
  if (message) return message;
  return code === CLIENT_FORBIDDEN_CODE
    ? t('net.clientForbidden')
    : t('net.accountBlocked');
}

/** Что клиент сообщает наружу, когда состояние сессии меняется. */
export interface ApiClientCallbacks {
  /** Токен получен автоматически — его нужно сохранить на устройстве. */
  onTokenRefreshed?: (token: string) => void;
  /**
   * Сессия продлена по токену продления: нужно сохранить оба токена.
   *
   * Отдельно от onTokenRefreshed: там речь о повторном входе по паролю, здесь
   * — о продлении без пароля. Токен продления меняется при каждом продлении,
   * и если его не сохранить, следующее истечение снова потребует пароля.
   */
  onTokensRefreshed?: (token: string, refreshToken: string) => void;
  /** Войти автоматически не удалось: нужен ручной вход. */
  onAuthLost?: () => void;
  /**
   * Учётная запись заблокирована администратором.
   *
   * Отдельно от onAuthLost: войти заново здесь не поможет, и показывать
   * экран входа с предложением ввести пароль было бы обманом. Приложение
   * показывает текст сервера и ждёт, пока блокировку снимут.
   */
  onBlocked?: (message: string) => void;
}

/** Конфиг запроса с пометкой о попытке повторного входа. */
type RetryableConfig = InternalAxiosRequestConfig & { _authRetried?: boolean };

/**
 * Клиент REST API сервера NVR.
 *
 * Экземпляр создаётся на каждый сервер, потому что базовый адрес у них
 * разный. Токен подставляется в заголовок Authorization.
 */
export class ApiClient {
  private http: AxiosInstance;
  private token: string | null;
  /**
   * Токен продления. Живёт месяц и умеет только одно — обменяться на новую
   * пару, поэтому лежит отдельно от рабочего.
   *
   * Пока его нет (сервер старой сборки), истечение токена закрывается
   * повторным входом по сохранённому паролю — как было раньше.
   */
  private refreshToken: string | null = null;

  constructor(
    public readonly baseUrl: string,
    token: string | null = null,
    private credentials: ApiCredentials | null = null,
    private callbacks: ApiClientCallbacks = {},
  ) {
    this.token = token;
    this.http = axios.create({
      baseURL: `${baseUrl.replace(/\/+$/, '')}/api/v1`,
      // Таймаут небольшой: если сервер недоступен, пользователь должен
      // узнать об этом сразу, а не ждать полминуты. Для превью кадров
      // сервер отвечает быстро, а долгие операции — это HLS, он идёт
      // не через axios.
      timeout: 15000,
      // Не выбрасываем ошибки 4xx/5xx наружу как исключения axios:
      // разбираем их сами, чтобы показать понятный текст.
      validateStatus: (status) => status >= 200 && status < 500,
    });

    this.http.interceptors.request.use((config) => {
      if (this.token) {
        config.headers.Authorization = `Bearer ${this.token}`;
      }
      return config;
    });

    // Автоматический повторный вход при истёкшем токене.
    //
    // 401 приходит сюда обычным ответом, а не исключением: выше задан
    // validateStatus, пропускающий коды ниже 500 — ошибки разбираются в
    // методах, чтобы показывать понятный текст. Поэтому статус проверяем
    // сами.
    //
    // Попытка ровно одна на запрос: если и пароль уже не подходит, вход не
    // поможет, а зацикливание здесь хуже ошибки.
    this.http.interceptors.response.use(async (response) => {
      const config = response.config as RetryableConfig;

      // Блокировка учётной записи: показываем текст сервера и ничего не
      // пытаемся сделать сами. Проверяется раньше 401: заблокированный
      // ответ приходит с кодом 403, но при смене кода ответа на 401
      // автоматический повторный вход оставил бы человека на экране входа
      // без объяснения причины.
      const blocked = readBlockedMessage(response.data);
      if (blocked) {
        this.callbacks.onBlocked?.(blocked);
        return response;
      }

      if (response.status !== 401 || config.url === '/auth/login') {
        return response;
      }

      if (config._authRetried || !this.credentials) {
        // Сессия была, но войти заново нечем — просим показать экран входа.
        // Если же запрос шёл вообще без токена (первый вход), молчим:
        // сообщение про истёкший срок здесь было бы ложным.
        if (config.headers?.Authorization) {
          this.callbacks.onAuthLost?.();
        }
        return response;
      }

      config._authRetried = true;

      // Сначала продление: пароль на устройстве не нужен, и работает даже
      // для входа по QR-коду, где пароля нет вовсе.
      if (this.refreshToken) {
        const renewed = await this.renew();
        if (renewed) {
          config.headers.Authorization = `Bearer ${renewed}`;
          return await this.http.request(config);
        }
      }

      try {
        if (!this.credentials) {
          // Ни продления, ни пароля — остаётся попросить войти руками.
          this.callbacks.onAuthLost?.();
          return response;
        }
        const fresh = await this.login(
          this.credentials.username,
          this.credentials.password,
        );
        this.setToken(fresh.token);
        this.callbacks.onTokenRefreshed?.(fresh.token);
        config.headers.Authorization = `Bearer ${fresh.token}`;
        return await this.http.request(config);
      } catch {
        // Сохранённые данные больше не подходят: сменили пароль или сняли
        // права. Просим показать экран входа, но сервер из списка НЕ
        // удаляем — адрес и логин по-прежнему верны, вводить нужно только
        // пароль.
        this.callbacks.onAuthLost?.();
        return response;
      }
    });
  }

  /** Обновляет токен доступа (после входа или выхода). */
  setToken(token: string | null): void {
    this.token = token;
  }

  /** Запоминает токен продления (после входа или продления сессии). */
  setRefreshToken(token: string | null): void {
    this.refreshToken = token;
  }

  /**
   * Продлевает сессию токеном продления.
   *
   * Ходим «сырым» axios без заголовка Authorization: эндпоинт публичный, а
   * старый рабочий токен уже истёк — подставлять его нет смысла.
   *
   * Возвращает новый рабочий токен или null, если продлить не удалось
   * (сервер старой сборки, токен отозван, учётная запись заблокирована).
   */
  private async renew(): Promise<string | null> {
    if (!this.refreshToken) return null;
    try {
      const response = await axios.post(
        `${this.baseUrl.replace(/\/+$/, '')}/api/v1/auth/refresh`,
        { refresh_token: this.refreshToken },
        { timeout: 15000, validateStatus: (status) => status >= 200 && status < 500 },
      );
      const blocked = readBlockedMessage(response.data);
      if (blocked) {
        this.callbacks.onBlocked?.(blocked);
        return null;
      }
      const data = response.data as { token?: string; refresh_token?: string };
      if (response.status !== 200 || !data.token) return null;
      this.setToken(data.token);
      if (data.refresh_token) {
        this.setRefreshToken(data.refresh_token);
        this.callbacks.onTokensRefreshed?.(data.token, data.refresh_token);
      } else {
        this.callbacks.onTokenRefreshed?.(data.token);
      }
      return data.token;
    } catch {
      return null;
    }
  }

  /** Запоминает учётные данные для автоматического входа. */
  setCredentials(credentials: ApiCredentials | null): void {
    this.credentials = credentials;
  }

  /** Вход в систему. */
  async login(username: string, password: string): Promise<LoginResult> {
    const response = await this.http.post('/auth/login', {
      username,
      password,
      // Метка клиента: сервер сверяет её с настройками учётной записи и
      // отказывает, если этому человеку разрешён только веб-интерфейс.
      client: 'app',
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('login'));
    }
    const result = response.data as LoginResult;
    // Токен продления запоминаем сразу: он нужен, когда рабочий истечёт.
    if (result.refresh_token) this.setRefreshToken(result.refresh_token);
    return result;
  }

  /**
   * Проверка доступности сервера.
   *
   * Используем публичный /health: он отвечает без авторизации, поэтому
   * проверку можно делать до входа и прямо на экране добавления сервера.
   * Ответ содержит версию, по ней можно судить, что это именно наш сервер.
   */
  async health(): Promise<{ status: string }> {
    const response = await axios.get(
      `${this.baseUrl.replace(/\/+$/, '')}/health`,
      { timeout: 8000, validateStatus: () => true },
    );
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('health'));
    }
    return response.data as { status: string };
  }

  /** Список камер. */
  async listCameras(): Promise<Camera[]> {
    const response = await this.http.get('/cameras');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('cameras'));
    }
    return (response.data ?? []) as Camera[];
  }

  /**
   * Текущие настройки камеры: кодирование, ночной режим, OSD.
   *
   * Сервер читает их у самой камеры, а не из своей базы: подойдёт только
   * та модель, которую он умеет настраивать. Для остальных приходит
   * `read_only` с причиной — это не ошибка, а честное «нельзя».
   */
  async getCameraSettings(cameraId: string): Promise<CameraSettingsView> {
    const response = await this.http.get(`/cameras/${cameraId}/settings`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('camera settings'));
    }
    return response.data as CameraSettingsView;
  }

  /** Изменяет только те поля, которые пришли: остальные не трогаются. */
  async updateCameraSettings(
    cameraId: string,
    patch: Partial<CameraSettings>,
  ): Promise<CameraSettingsView | null> {
    const response = await this.http.patch(`/cameras/${cameraId}/settings`, patch);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('camera settings'));
    }
    // Ответ может быть и `{"status":"saved"}`, если перечитать настройки
    // после записи не удалось: камера их применила, но не отдала обратно.
    return response.data?.settings ? (response.data as CameraSettingsView) : null;
  }

  /** Настройки звука камеры. */
  async getAudioSettings(cameraId: string): Promise<AudioSettings> {
    const response = await this.http.get(`/cameras/${cameraId}/audio`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('audio settings'));
    }
    return response.data as AudioSettings;
  }

  /** Изменяет только присланные поля настроек звука. */
  async updateAudioSettings(
    cameraId: string,
    patch: Partial<AudioSettings>,
  ): Promise<AudioSettings> {
    const response = await this.http.patch(`/cameras/${cameraId}/audio`, patch);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('audio settings'));
    }
    return response.data as AudioSettings;
  }

  /**
   * Реквизиты собственной телефонной линии.
   *
   * Сервер выдаёт их вместе с номером: у каждого, кто входит в систему,
   * есть свой внутренний номер, и приложению не нужно ничего настраивать
   * руками. Пароль приходит только сюда — в разделе домофонии он скрыт.
   */
  async getMyLine(): Promise<SipLineInfo | null> {
    const response = await this.http.get('/sip/my-line');
    // 404 означает «телефония не настроена на этом сервере» — это не сбой
    // приложения: звонков просто нет, и экран это покажет словами.
    if (response.status === 404) {
      return null;
    }
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('sip-line'));
    }
    return response.data as SipLineInfo;
  }

  /**
   * Вход по коду подключения из QR-кода панели.
   *
   * Код выдаёт администратор из карточки пользователя: он одноразовый и
   * живёт десять минут. Пароль здесь не нужен — код уже означает «этому
   * человеку разрешено подключиться», и заставлять его набирать пароль на
   * телефоне было бы лишним шагом.
   */
  async qrLogin(code: string): Promise<LoginResult> {
    const response = await this.http.post('/auth/qr', { code });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('qr-login'));
    }
    return response.data as LoginResult;
  }

  /** Абоненты домофонии: панели, трубки, камеры с кнопкой вызова. */
  async listSipAccounts(): Promise<SipAccountBrief[]> {
    const response = await this.http.get('/sip/accounts');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('sip-accounts'));
    }
    return (response.data ?? []) as SipAccountBrief[];
  }

  /** Группы вызова: звонок в группу поднимает всех её участников. */
  async listSipGroups(): Promise<SipGroupBrief[]> {
    const response = await this.http.get('/sip/groups');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('sip-groups'));
    }
    return (response.data ?? []) as SipGroupBrief[];
  }

  /**
   * Журнал звонков; с onlyMissed — только неотвеченные.
   *
   * mine=true запрашивает личный журнал: сервер отдаёт только звонки на
   * линию этого человека. Параметр передаём всегда — так в приложении
   * нельзя увидеть чужие вызовы, даже если у учётной записи есть право на
   * полный журнал (диспетчеру нужен экран на компьютере, а не в телефоне).
   */
  async listSipCalls(
    options: { limit?: number; onlyMissed?: boolean } = {},
  ): Promise<SipCallRecord[]> {
    const response = await this.http.get('/sip/calls', {
      params: {
        limit: options.limit ?? 50,
        only_missed: options.onlyMissed ? 'true' : undefined,
        mine: 'true',
      },
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('sip-calls'));
    }
    return (response.data ?? []) as SipCallRecord[];
  }

  /**
   * Сообщает серверу токен устройства для push-уведомлений.
   *
   * Вызывается при каждом входе: токен меняется при переустановке и иногда
   * сам по себе, а сервер должен знать, куда отправлять тревоги. Повторная
   * регистрация того же токена просто обновляет владельца.
   */
  async registerPushToken(
    token: string,
    platform: string,
    deviceName: string,
  ): Promise<void> {
    const response = await this.http.post('/notifications/register', {
      token,
      platform,
      device_name: deviceName,
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('push-register'));
    }
  }

  /**
   * Забывает токен устройства.
   *
   * Вызывается при выходе из аккаунта: иначе тревоги продолжали бы
   * приходить на телефон, с которого человек уже вышел.
   */
  async unregisterPushToken(token: string): Promise<void> {
    const response = await this.http.delete('/notifications/register', {
      data: { token },
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('push-unregister'));
    }
  }

  /** Адреса потоков одной камеры. */
  async getStream(cameraId: string): Promise<StreamInfo> {
    const response = await this.http.get(`/cameras/${cameraId}/stream`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('stream'));
    }
    return response.data as StreamInfo;
  }

  /** Статус звука камеры: кодек, наличие звука и обратного канала. */
  async getAudioStatus(cameraId: string): Promise<AudioStatus> {
    const response = await this.http.get(`/cameras/${cameraId}/audio/status`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('audio'));
    }
    return response.data as AudioStatus;
  }

  /**
   * Обмен SDP для живого просмотра по WebRTC (WHEP через бэкенд).
   *
   * Сервер принимает оффер клиента, отдаёт готовый ответ медиасервера.
   * Тело запроса и ответа — не JSON, а SDP, поэтому axios нужно явно
   * попросить не трогать данные: по умолчанию он превратил бы строку
   * в JSON со кавычками, и медиасервер её не разобрал бы.
   *
   * Таймаут больше общего: первое подключение поднимает поток камеры
   * на сервере, и это может занять несколько секунд.
   */
  async webrtcExchange(
    cameraId: string,
    offerSdp: string,
    options: { sub?: boolean; mic?: string } = {},
  ): Promise<string> {
    const response = await this.http.post(`/cameras/${cameraId}/webrtc`, offerSdp, {
      params: {
        stream: options.sub ? 'sub' : 'main',
        mic: options.mic || undefined,
      },
      headers: { 'Content-Type': 'application/sdp', Accept: 'application/sdp' },
      responseType: 'text',
      transformRequest: [(data) => data],
      timeout: 25000,
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('webrtc'));
    }
    return String(response.data);
  }

  /**
   * Движение поворотной камеры.
   *
   * pan/tilt — доля скорости в диапазоне −1…1, zoom — скорость зума.
   * Сервер сам остановит движение через duration_ms: камера не умеет
   * держать команду бесконечно, а оператору нужен шаг за нажатие.
   */
  async ptzMove(
    cameraId: string,
    move: { pan: number; tilt: number; zoom?: number; durationMs?: number },
  ): Promise<void> {
    const response = await this.http.post(`/cameras/${cameraId}/ptz/move`, {
      pan: move.pan,
      tilt: move.tilt,
      zoom: move.zoom ?? 0,
      duration_ms: move.durationMs ?? 500,
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('ptz'));
    }
  }

  /** Останавливает движение камеры. */
  async ptzStop(cameraId: string): Promise<void> {
    const response = await this.http.post(`/cameras/${cameraId}/ptz/stop`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('ptz'));
    }
  }

  /** Доступность PTZ и текущее положение (если камера его отдаёт). */
  async ptzStatus(cameraId: string): Promise<{ supported?: boolean }> {
    const response = await this.http.get(`/cameras/${cameraId}/ptz/status`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('ptz'));
    }
    return response.data as { supported?: boolean };
  }

  /** Список сохранённых положений камеры. */
  async ptzPresets(cameraId: string): Promise<Array<{ token: string; name?: string }>> {
    const response = await this.http.get(`/cameras/${cameraId}/ptz/presets`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('ptz'));
    }
    const data = response.data as { presets?: Array<{ token: string; name?: string }> };
    return data.presets ?? [];
  }

  /** Переход к сохранённому положению. */
  async ptzGotoPreset(cameraId: string, token: string): Promise<void> {
    const response = await this.http.post(`/cameras/${cameraId}/ptz/presets/goto`, { token });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('ptz'));
    }
  }

  /** Страница архива записей. */
  async listRecordings(params: {
    cameraId?: string;
    page?: number;
    pageSize?: number;
    trigger?: string;
    search?: string;
    /** Начало периода (включительно), время с часовым поясом. */
    from?: string;
    /** Конец периода (не включается). */
    to?: string;
  }): Promise<RecordingsPage> {
    const response = await this.http.get('/recordings', {
      params: {
        camera_id: params.cameraId,
        page: params.page ?? 1,
        page_size: params.pageSize ?? 20,
        trigger: params.trigger || undefined,
        search: params.search || undefined,
        from: params.from || undefined,
        to: params.to || undefined,
      },
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('recordings'));
    }
    return response.data as RecordingsPage;
  }

  /** Одна запись со свежей ссылкой на файл. */
  /**
   * Запись, внутри которой произошло событие.
   *
   * В базе прямой связи нет: клип собирается по тревоге, и его границы
   * известны только по времени. Сервер ищет запись камеры, в которую
   * попало время события, и отдаёт её в том же виде, что архив.
   */
  async getEventRecording(eventId: string): Promise<Recording> {
    const response = await this.http.get(`/events/${eventId}/recording`);
    if (response.status === 404) {
      // 404 здесь — не сбой, а ответ «клипа нет»: событие могло попасть в
      // промежуток между записями или клип уже удалён по сроку хранения.
      // Помечаем это флагом, чтобы экран не писал «проверьте связь».
      const missing = new Error(t('events.noRecording')) as Error & {
        notFound?: boolean;
      };
      missing.notFound = true;
      throw missing;
    }
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('recording'));
    }
    return response.data as Recording;
  }

  /**
   * Голосовой вопрос помощнику.
   *
   * Запись уходит multipart'ом: распознаёт сервер, приложение только
   * присылает файл. Ответ тот же, что на текстовый вопрос, плюс
   * расшифровка — её видно в ленте, чтобы человек проверил, что его
   * услышали правильно.
   */
  async askAssistantVoice(uri: string): Promise<{
    transcript: string;
    text: string;
    media?: AssistantAnswer['media'];
    proposal?: AssistantAnswer['proposal'];
  }> {
    const form = new FormData();
    form.append('audio', {
      uri,
      type: 'audio/mp4',
      name: 'question.m4a',
    } as unknown as Blob);
    const response = await this.http.post('/assistant/voice', form, {
      headers: { 'Content-Type': 'multipart/form-data' },
      // Распознавание и ответ модели вместе занимают секунды.
      timeout: 120000,
    });
    if (response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('voice question failed'),
      );
    }
    return response.data;
  }

  async getRecording(id: string): Promise<Recording> {
    const response = await this.http.get(`/recordings/${id}`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('recording'));
    }
    return response.data as Recording;
  }

  /**
   * Страница журнала событий детекции.
   *
   * Сервер уже фильтрует события по доступу к камерам, поэтому список
   * приходит только с тем, что пользователю видно. Второй копии правила на
   * телефоне нет и не нужно.
   */
  /**
   * Вопрос помощнику: ответ и, если просили, файл с камеры.
   *
   * Таймаут длиннее обычного: ответ собирает языковая модель и зрячая
   * модель описания кадра, а на процессоре это секунды.
   */
  async askAssistant(text: string): Promise<AssistantAnswer> {
    const response = await this.http.post(
      '/assistant/ask',
      { text },
      { timeout: 60000 },
    );
    if (response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('помощник не ответил'),
      );
    }
    return response.data as AssistantAnswer;
  }

  /**
   * Создаёт задачу наблюдения после подтверждения в карточке.
   *
   * Канал всегда push: задача из приложения адресована владельцу токена,
   * и сервер сам подставляет получателя.
   */
  async createWatchTask(proposal: WatchProposal): Promise<void> {
    const response = await this.http.post(
      '/watch-tasks',
      { ...proposal, channel: 'push' },
      { timeout: 15000 },
    );
    if (response.status !== 201) {
      throw toApiError(
        response.status,
        response.data,
        new Error('watch task create failed'),
      );
    }
  }

  /** Список задач наблюдения текущего пользователя. */
  async listWatchTasks(): Promise<WatchTask[]> {
    const response = await this.http.get('/watch-tasks', { timeout: 15000 });
    if (response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('watch task list failed'),
      );
    }
    return (response.data?.tasks ?? []) as WatchTask[];
  }

  /**
   * История срабатываний задачи.
   *
   * before — время самого раннего уже показанного срабатывания: листаем по
   * времени, а не по номеру страницы, иначе новые записи сдвигают список и
   * одно и то же показывается дважды.
   */
  async listWatchTaskHits(
    id: string,
    options?: { limit?: number; before?: string },
  ): Promise<WatchHit[]> {
    const params: Record<string, string> = {};
    if (options?.limit) {
      params.limit = String(options.limit);
    }
    if (options?.before) {
      params.before = options.before;
    }
    const response = await this.http.get(`/watch-tasks/${id}/hits`, {
      params,
      timeout: 15000,
    });
    if (response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('watch task hits failed'),
      );
    }
    return (response.data?.hits ?? []) as WatchHit[];
  }

  /** Включает или выключает задачу, не удаляя критерии. */
  async setWatchTaskActive(id: string, active: boolean): Promise<void> {
    const response = await this.http.patch(
      `/watch-tasks/${id}`,
      { active },
      { timeout: 15000 },
    );
    if (response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('watch task update failed'),
      );
    }
  }

  /** Удаляет задачу наблюдения. */
  async deleteWatchTask(id: string): Promise<void> {
    const response = await this.http.delete(`/watch-tasks/${id}`, {
      timeout: 15000,
    });
    if (response.status !== 204 && response.status !== 200) {
      throw toApiError(
        response.status,
        response.data,
        new Error('watch task delete failed'),
      );
    }
  }

  async listEvents(params: {
    page?: number;
    pageSize?: number;
    cameraId?: string;
    objectClass?: string;
  }): Promise<EventsPage> {
    const response = await this.http.get('/events', {
      params: {
        page: params.page ?? 1,
        page_size: params.pageSize ?? 20,
        camera_id: params.cameraId || undefined,
        object_class: params.objectClass || undefined,
      },
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('events'));
    }
    return response.data as EventsPage;
  }

  /**
   * Поиск по архиву: слова и смысл.
   *
   * `q` — фраза обычными словами («красная машина», «Катя»). Сервер сам
   * решает, искать по словам или по вектору кадра, и возвращает найденные
   * события за период. Период задаётся датами включительно (`fromDate`,
   * `toDate`), не больше 92 дней — ограничение сервера.
   */
  async searchArchive(params: {
    q: string;
    fromDate?: string;
    toDate?: string;
    cameraId?: string;
    limit?: number;
    offset?: number;
  }): Promise<SemanticSearchPage> {
    const response = await this.http.get('/archive/search', {
      params: {
        q: params.q,
        from_date: params.fromDate || undefined,
        to_date: params.toDate || undefined,
        camera_id: params.cameraId || undefined,
        limit: params.limit ?? 40,
        offset: params.offset ?? 0,
      },
      // Обычного таймаута здесь мало: «по смыслу» — это ещё и разбор фразы
      // моделью, а на процессоре он занимает секунды-десятки секунд.
      timeout: 60000,
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('search'));
    }
    return response.data as SemanticSearchPage;
  }

  /**
   * Справочник известных лиц.
   *
   * Нужен, чтобы искать «когда видели Катю» выбором человека, а не набором
   * имени руками. Недоступен без прав на распознавание — вызывающий код
   * прячет выбор, если список не пришёл.
   */
  async listFaces(): Promise<KnownFaceBrief[]> {
    const response = await this.http.get('/faces');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('faces'));
    }
    const data = response.data as { faces?: KnownFaceBrief[] };
    return data.faces || [];
  }

  /** Справочник известных автомобильных номеров — для поиска по машине. */
  async listPlates(): Promise<KnownPlateBrief[]> {
    const response = await this.http.get('/plates');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('plates'));
    }
    const data = response.data as { plates?: KnownPlateBrief[] };
    return data.plates || [];
  }

  /**
   * Время сервера.
   *
   * Телефон рисует метку времени на живом видео; часы устройства могут
   * отставать или идти в другом поясе, поэтому смещение берётся у сервера.
   */
  async getServerTime(): Promise<{
    time: string;
    unix: number;
    timezone: string;
    offset_seconds: number;
  }> {
    const response = await this.http.get('/time');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('time'));
    }
    return response.data;
  }

  /** Список контроллеров СКУД. */
  async listAccessControllers(): Promise<AccessController[]> {
    const response = await this.http.get('/acs/controllers');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('acs'));
    }
    return (response.data ?? []) as AccessController[];
  }

  /** Двери контроллера. */
  async listAccessDoors(controllerId: string): Promise<AccessDoor[]> {
    const response = await this.http.get(`/acs/controllers/${controllerId}/doors`);
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('acs'));
    }
    return (response.data ?? []) as AccessDoor[];
  }

  /**
   * Открывает дверь.
   *
   * Тело запроса обязательное: сервер отвергает открытие без явного
   * идентификатора двери (защита от случайного открытия не той точки).
   */
  async openAccessDoor(controllerId: string, doorId: string): Promise<void> {
    const response = await this.http.post(`/acs/doors/${controllerId}/open`, {
      door_id: doorId,
    });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('door'));
    }
  }

  /** Последние события проходов. */
  /** Состояние охраны: режим, список режимов, камеры под охраной. */
  async getSecurityOverview(): Promise<SecurityOverview> {
    const response = await this.http.get('/security/overview');
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('security'));
    }
    return response.data as SecurityOverview;
  }

  /**
   * Переключение режима охраны.
   *
   * Причина необязательна, но попадает в журнал: через месяц по ней видно,
   * почему охрану сняли именно в этот момент.
   */
  async setSecurityMode(mode: string, reason = ''): Promise<SecurityOverview> {
    const response = await this.http.post('/security/mode', { mode, reason });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('security'));
    }
    return response.data as SecurityOverview;
  }

  /** Журнал переключений: кто ставил и снимал охрану. */
  async listSecurityLog(limit = 50): Promise<SecurityLogItem[]> {
    const response = await this.http.get('/security/log', { params: { limit } });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('security'));
    }
    const data = response.data as { items?: SecurityLogItem[] };
    return data.items ?? [];
  }

  async listAccessEvents(limit = 30): Promise<AccessEvent[]> {
    const response = await this.http.get('/acs/events', { params: { limit } });
    if (response.status !== 200) {
      throw toApiError(response.status, response.data, new Error('acs'));
    }
    const data = response.data as { events?: AccessEvent[] } | AccessEvent[];
    return Array.isArray(data) ? data : data.events ?? [];
  }
}

/**
 * Превращает ответ сервера в понятную ошибку.
 *
 * Сервер отвечает `{"error": "..."}` на английском, поэтому частые случаи
 * переводим сами. Остальное показываем как есть: подменять незнакомый
 * текст своим хуже, чем показать оригинал — по нему можно искать причину.
 */
export function toApiError(
  status: number,
  data: unknown,
  original: Error,
): Error {
  const serverMessage =
    data && typeof data === 'object' && 'error' in data
      ? String((data as { error: unknown }).error)
      : '';
  const code =
    data && typeof data === 'object' && 'code' in data
      ? String((data as { code: unknown }).code)
      : '';

  // Блокировка учётной записи: текст сервера важнее общего «доступ
  // запрещён» — человек должен понять, что дело не в правах, а в самом
  // доступе, и что нужно обратиться к администратору.
  if ((code === ACCOUNT_BLOCKED_CODE || code === CLIENT_FORBIDDEN_CODE) && serverMessage) {
    return new Error(serverMessage);
  }

  if (status === 401) {
    return new Error(t('net.invalidCredentials'));
  }
  if (status === 403) {
    return new Error(t('net.forbidden'));
  }
  if (status === 404) {
    return new Error(t('net.notFound'));
  }
  if (status >= 500) {
    return new Error(
      serverMessage
        ? t('net.serverError', { message: serverMessage })
        : t('net.serverStatus', { status }),
    );
  }
  if (serverMessage) {
    return new Error(serverMessage);
  }
  return original;
}

/**
 * Превращает ошибку сети в понятное сообщение.
 *
 * Отдельная функция нужна потому, что сбои соединения — самая частая
 * проблема при подключении к камерам, и «Network Error» пользователю
 * ничего не объясняет.
 */
export function describeNetworkError(error: unknown): string {
  if (axios.isAxiosError(error)) {
    const axiosError = error as AxiosError;
    if (axiosError.code === 'ECONNABORTED') {
      return t('net.timeout');
    }
    if (axiosError.code === 'ERR_NETWORK') {
      return t('net.connectFailed');
    }
    if (axiosError.response) {
      return toApiError(
        axiosError.response.status,
        axiosError.response.data,
        axiosError,
      ).message;
    }
  }
  if (error instanceof Error && error.message) {
    return error.message;
  }
  return t('net.unknownError');
}
