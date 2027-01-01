import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { camerasAPI, eventsAPI, DetectionEvent, TriggerType } from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useLiveEvents } from '../hooks/useLiveEvents'
import { TriggerBadges } from '../components/TriggerBadges'
import { AlertTriangle, Car, User, Dog, Package, Eye, X, Download, DoorOpen, Lock, LockOpen, Trash2 } from 'lucide-react'
import { authToken } from '../host/hostBridge'
import { useToast } from '../context/ToastContext'
import { vehicleAttrsText, vehicleFromMetadata } from '../utils/vehicleAttrs'

const classIcons: Record<string, any> = {
  person: User,
  car: Car,
  truck: Car,
  dog: Dog,
  package: Package,
  // Внешний сигнал: событие без объекта в кадре (ворота, шлейф, HA).
  // Своя иконка нужна, чтобы в ленте оно не путалось с детекцией.
  external: DoorOpen,
}

const classColors: Record<string, string> = {
  person: '#5b7fff',
  car: '#ff9f0a',
  truck: '#ff6b35',
  dog: '#34c759',
  package: '#af52de',
  external: '#ffd60a',
}

/// Классы объектов в фильтре: код и ключ перевода.
///
/// Подписи лежат в переводах, а не рядом с кодом: класс — часть протокола
/// распознавания, а текст должен быть на языке оператора.
/** Типы событий: то, чем событие является, а не какой объект в кадре. */
const KIND_OPTIONS: { value: string; key: string }[] = [
  { value: 'object', key: 'eventsPage.kindObject' },
  { value: 'line', key: 'eventsPage.kindLine' },
  { value: 'face', key: 'eventsPage.kindFace' },
  { value: 'plate', key: 'eventsPage.kindPlate' },
  { value: 'speed', key: 'eventsPage.kindSpeed' },
]

const OBJECT_OPTIONS: { value: string; key: string }[] = [
  { value: 'person', key: 'eventsPage.objPerson' },
  { value: 'car', key: 'eventsPage.objCar' },
  { value: 'plate', key: 'eventsPage.objPlate' },
  { value: 'face', key: 'eventsPage.objFace' },
  { value: 'truck', key: 'eventsPage.objTruck' },
  { value: 'bus', key: 'eventsPage.objBus' },
  { value: 'motorcycle', key: 'eventsPage.objMotorcycle' },
  { value: 'dog', key: 'eventsPage.objDog' },
  { value: 'cat', key: 'eventsPage.objCat' },
]

/** Подписи к причинам записи (триггерам). Код приходит с сервера. */
const TRIGGER_KEYS: Record<string, string> = {
  manual: 'eventsPage.triggerManual',
  always: 'eventsPage.triggerAlways',
  object: 'eventsPage.triggerObject',
  line: 'eventsPage.triggerLine',
  face: 'eventsPage.triggerFace',
  plate: 'eventsPage.triggerPlate',
  acs: 'eventsPage.triggerAcs',
}

function triggerText(t: (key: string) => string, code: string): string {
  const key = TRIGGER_KEYS[code]
  return key ? t(key) : code
}

/** Есть ли у события сохранённый снимок. */
function hasSnapshot(ev: DetectionEvent): boolean {
  return Boolean(ev.snapshot_path)
}

/** URL снимка события. Токен в query: <img> не передаёт заголовок Authorization. */
function snapshotSrc(eventId: string): string {
  const token = authToken()
  return `/api/v1/events/${eventId}/snapshot${token ? `?jwt=${encodeURIComponent(token)}` : ''}`
}

export default function EventsPage() {
  const { t } = useTranslation()
  const toast = useToast()
  // Событие, над которым сейчас идёт запрос (защита или удаление):
  // кнопки занятой строки неактивны, чтобы не отправить действие дважды.
  const [busyId, setBusyId] = useState<string | null>(null)
  const [page, setPage] = useState(1)
  // Фильтр «только со снимками»: основная задача — просмотр кадров детекции,
  // события без картинки в этом режиме только мешают.
  const [onlySnapshots, setOnlySnapshots] = useState(false)
  // Класс объекта для фильтра: лицо, номер, человек...
  const [objectClass, setObjectClass] = useState('')
  // Тип события: «пересечения линии» и «люди» — разные вопросы, и одним
  // классом объекта их не задать (линия у человека и у машины одна).
  const [kind, setKind] = useState('')
  // Снимок, открытый на весь экран
  const [preview, setPreview] = useState<DetectionEvent | null>(null)
  // Поиск по распознанному номеру и по имени из справочника. Ищем на сервере:
  // номер лежит в метаданных события, и перебирать их в браузере нельзя —
  // на странице всего 20 записей из десятков тысяч.
  const [search, setSearch] = useState('')
  // Поиск отправляем с задержкой: иначе запрос уходил бы на каждую букву.
  const [searchQuery, setSearchQuery] = useState('')
  // Период: сколько последних часов показывать. 0 — без ограничения.
  const [periodHours, setPeriodHours] = useState(24)
  // Камера: пусто — все камеры.
  const [cameraId, setCameraId] = useState('')
  const [cameras, setCameras] = useState<{ id: string; name: string }[]>([])

  // Список камер нужен для фильтра: без него оператор ищет нужную камеру
  // в общем списке событий и угадывает её имя.
  useEffect(() => {
    camerasAPI.list()
      .then((res) => setCameras((res.data || []).map((c: any) => ({ id: c.id, name: c.name }))))
      .catch(() => setCameras([]))
  }, [])

  // Задержка перед поиском: человек печатает номер целиком, и запрос на
  // каждую букву был бы лишней работой и для сервера, и для глаз.
  useEffect(() => {
    const timer = setTimeout(() => { setSearchQuery(search.trim()); setPage(1) }, 400)
    return () => clearTimeout(timer)
  }, [search])

  const from = periodHours > 0
    ? new Date(Date.now() - periodHours * 3600 * 1000).toISOString()
    : undefined

  const { data, loading, refetch, refetchSilent } = useAsync<any>(
    () => eventsAPI.list({
      page,
      page_size: 20,
      object_class: objectClass || undefined,
      kind: kind || undefined,
      camera_id: cameraId || undefined,
      from,
      search: searchQuery || undefined,
    }),
    [page, objectClass, kind, cameraId, periodHours, searchQuery],
  )

  /**
   * Живое обновление ленты.
   *
   * Подпись к кадру считается зрячей моделью уже после события, поэтому
   * в загруженном списке её нет: без обновления оператор видел описания
   * только после перезагрузки приложения. Поток событий служит сигналом —
   * перечитываем список тихо, без спиннера и без потери места на странице.
   *
   * Задержка нужна, потому что события идут пачками (движение, звук, лица),
   * и запрос на каждое — лишняя работа серверу.
   */
  const refreshTimer = useRef<number | null>(null)
  const { connected: liveConnected } = useLiveEvents((event) => {
    if (event.type !== 'detection' && event.type !== 'caption'
        && event.type !== 'audio' && event.type !== 'access') {
      return
    }
    if (refreshTimer.current !== null) return
    refreshTimer.current = window.setTimeout(() => {
      refreshTimer.current = null
      void refetchSilent()
    }, 1500)
  })

  // Таймер снимаем при уходе со страницы: иначе он дёрнет запрос после
  // размонтирования.
  useEffect(() => () => {
    if (refreshTimer.current !== null) {
      window.clearTimeout(refreshTimer.current)
      refreshTimer.current = null
    }
  }, [])

  const allEvents: DetectionEvent[] = data?.events || []
  // Состояние очереди описаний: когда зрячая модель занята детекцией,
  // описания приходят с задержкой в десятки секунд, а часть кадров
  // остаётся без них. Без этой строки оператор считает, что подписи
  // сломались.
  const captions = data?.captions as
    | { queued: number; dropped: number; stale: number; last_ms: number; cooling: boolean }
    | undefined
  // Предупреждение показываем только когда описания действительно
  // задерживаются: модель на паузе или за заданиями выросла очередь.
  // Медленная подпись без очереди — обычная работа на слабой карте,
  // и напоминать о ней каждый раз незачем.
  const captionLag = captions && (captions.cooling || captions.queued > 0)
  // Фильтр «со снимками» применяем на клиенте: снимок хранится в самом событии,
  // а отдельный фильтр в API не нужен ради одного чекбокса.
  const events = onlySnapshots ? allEvents.filter(hasSnapshot) : allEvents
  const total = data?.total || 0
  const totalPages = Math.ceil(total / 20)

  // Защита события от удаления. Сервер снимает/ставит флаг, после чего
  // список перечитывается тихо: место на странице при этом не теряется, а
  // иконка замка сразу показывает новое состояние.
  const toggleProtect = async (ev: DetectionEvent) => {
    setBusyId(ev.id)
    try {
      await eventsAPI.setProtected(ev.id, !ev.protected)
      toast.success(ev.protected ? t('eventsPage.unprotected') : t('eventsPage.protected'))
      await refetchSilent()
    } catch {
      toast.error(t('eventsPage.protectFailed'))
    } finally {
      setBusyId(null)
    }
  }

  // Удаление события. Спрашиваем подтверждение, потому что снимок уйдёт
  // вместе с ним, а восстановить его нечем.
  const removeEvent = async (ev: DetectionEvent) => {
    if (!confirm(t('eventsPage.confirmDelete'))) return
    setBusyId(ev.id)
    try {
      await eventsAPI.remove(ev.id)
      toast.success(t('eventsPage.deleted'))
      if (preview?.id === ev.id) setPreview(null)
      await refetchSilent()
    } catch {
      // Чаще всего — 409: событие успели защитить в другой вкладке.
      toast.error(t('eventsPage.deleteFailed'))
    } finally {
      setBusyId(null)
    }
  }

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('eventsPage.title')}</h1>
          <p>{t('eventsPage.subtitle', { count: total })}</p>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          {/* Лента обновляется сама по живому потоку. Индикатор нужен,
              чтобы «список не меняется» не путали с «событий нет». */}
          <span
            title={liveConnected
              ? t('eventsPage.liveOn')
              : t('eventsPage.liveOff')}
            style={{
              width: 8, height: 8, borderRadius: 4,
              background: liveConnected ? 'var(--success, #34c759)' : 'var(--text-muted, #8a8f98)',
            }}
          />
          <button className="btn btn-outline btn-sm" onClick={refetch}>
            {t('eventsPage.refresh')}
          </button>
        </div>
      </div>

      {/* Фильтры: снимки сохраняются не для каждого события, поэтому
          основной сценарий — «покажи только то, где есть кадр». */}
      <div className="card" style={{ marginBottom: 16, display: 'flex', gap: 16, flexWrap: 'wrap', alignItems: 'center' }}>
        <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer' }}>
          <input
            type="checkbox"
            checked={onlySnapshots}
            onChange={(e) => setOnlySnapshots(e.target.checked)}
          />
          {t('eventsPage.onlySnapshots')}
        </label>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <label style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('eventsPage.kindLabel')}</label>
          <select
            className="input"
            style={{ width: 170 }}
            value={kind}
            onChange={(e) => { setKind(e.target.value); setPage(1) }}
          >
            <option value="">{t('eventsPage.all')}</option>
            {KIND_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>{t(o.key)}</option>
            ))}
          </select>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <label style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('eventsPage.objectLabel')}</label>
          <select
            className="input"
            style={{ width: 160 }}
            value={objectClass}
            onChange={(e) => { setObjectClass(e.target.value); setPage(1) }}
          >
            <option value="">{t('eventsPage.all')}</option>
            {OBJECT_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>{t(o.key)}</option>
            ))}
          </select>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <label style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('eventsPage.cameraLabel')}</label>
          <select
            className="input"
            style={{ width: 200 }}
            value={cameraId}
            onChange={(e) => { setCameraId(e.target.value); setPage(1) }}
          >
            <option value="">{t('eventsPage.allCameras')}</option>
            {cameras.map((c) => (
              <option key={c.id} value={c.id}>{c.name}</option>
            ))}
          </select>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <label style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('eventsPage.periodLabel')}</label>
          <select
            className="input"
            style={{ width: 150 }}
            value={periodHours}
            onChange={(e) => { setPeriodHours(Number(e.target.value)); setPage(1) }}
          >
            <option value={1}>{t('eventsPage.periodHour')}</option>
            <option value={8}>{t('eventsPage.periodShift')}</option>
            <option value={24}>{t('eventsPage.periodDay')}</option>
            <option value={24 * 7}>{t('eventsPage.periodWeek')}</option>
            <option value={0}>{t('eventsPage.periodAll')}</option>
          </select>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, flex: '1 1 220px' }}>
          <input
            className="input"
            style={{ width: '100%' }}
            placeholder={t('eventsPage.searchPlaceholder')}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
        {onlySnapshots && (
          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
            {t('eventsPage.foundOf', { found: events.length, total: allEvents.length })}
          </span>
        )}
      </div>

      {captionLag && (
        <div className="card" style={{
          marginBottom: 12, padding: '10px 12px', fontSize: 12,
          color: 'var(--text-secondary)', borderColor: 'var(--warning, #f59e0b)',
        }}>
          {captions?.cooling
            ? t('eventsPage.captionCooling')
            : t('eventsPage.captionSlow', {
              sec: Math.round((captions?.last_ms ?? 0) / 1000),
              queued: captions?.queued ?? 0,
            })}
        </div>
      )}

      {events.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <AlertTriangle size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('eventsPage.empty')}</p>
        </div>
      ) : (
        <div className="card" style={{ padding: 0 }}>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>{t('eventsPage.thTime')}</th>
                  <th>{t('eventsPage.thObject')}</th>
                  <th>{t('eventsPage.thConfidence')}</th>
                  <th>{t('eventsPage.thCamera')}</th>
                  <th>{t('eventsPage.thCaption')}</th>
                  <th>{t('eventsPage.thSnapshot')}</th>
                  <th>{t('eventsPage.thActions')}</th>
                </tr>
              </thead>              <tbody>
                {events.map((ev) => {
                  const Icon = classIcons[ev.object_class] || Eye
                  const color = classColors[ev.object_class] || 'var(--text-secondary)'
                  // Признаки машины считаются один раз на строку: строка
                  // собирается из восьми полей метаданных, и вызов в разметке
                  // повторялся бы при каждой перерисовке списка.
                  const vehicleText = vehicleAttrsText(vehicleFromMetadata(ev.metadata))
                  return (
                    <tr key={ev.id}>
                      <td style={{ whiteSpace: 'nowrap', fontSize: 13 }}>
                        {new Date(ev.timestamp).toLocaleString('ru')}
                      </td>
                      <td>
                        <span style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                          <Icon size={18} style={{ color }} />
                          <span style={{ textTransform: 'capitalize' }}>
                            {ev.object_class === 'external'
                              ? t('eventsPage.classExternal')
                              : ev.object_class}
                          </span>
                          {ev.track_id && (
                            <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                              ID:{ev.track_id}
                            </span>
                          )}
                          {/* Пересечение линии: без пометки такое событие
                              выглядит в списке обычной детекцией объекта,
                              и понять, что сработала линия, невозможно. */}
                          {/* Распознанный номер показываем рядом с классом:
                              искать по нему можно, а увидеть его было негде. */}
                          {/* Все срабатывания события: лицо, номер, линия.
                              Класс объекта показан рядом иконкой, поэтому
                              его бейдж скрыт. */}
                          <TriggerBadges triggers={ev.triggers} objectClass={ev.object_class} />
                          {ev.metadata?.plate_text && (
                            <span
                              // Номер от зрячей модели, а не от OCR: ставим
                              // пунктирную рамку и подсказку — поиск находит
                              // такой номер так же, но верить ему можно меньше.
                              title={ev.metadata.plate_source === 'vlm'
                                ? 'Номер прочитала зрячая модель по снимку — сверьте с кадром'
                                : undefined}
                              style={{
                                fontFamily: 'monospace', fontWeight: 700,
                                fontSize: 12, padding: '1px 6px', borderRadius: 4,
                                background: 'rgba(10,132,255,0.15)',
                                color: '#0a84ff', whiteSpace: 'nowrap',
                                border: ev.metadata.plate_source === 'vlm'
                                  ? '1px dashed rgba(10,132,255,0.65)'
                                  : undefined,
                              }}
                            >
                              {String(ev.metadata.plate_text)}
                            </span>
                          )}
                          {ev.matched_name && (
                            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                              {ev.matched_name}
                            </span>
                          )}
                          {/* Пересечение линии: без пометки такое событие
                              выглядит в списке обычной детекцией объекта,
                              и понять, что сработала линия, невозможно. */}
                          {ev.metadata?.crossing && (
                            <span style={{
                              fontSize: 11, padding: '1px 6px', borderRadius: 4,
                              background: 'rgba(120,140,255,0.15)',
                              color: 'var(--accent)', whiteSpace: 'nowrap',
                            }}>
                              {ev.metadata.crossing === 'backward'
                                ? t('eventsPage.crossingBackward')
                                : t('eventsPage.crossingForward')}
                            </span>
                          )}
                          {/* Скорость машины по замерам на двух рубежах:
                              число и есть новость, поэтому бейдж заметный
                              и с единицами — иначе «73» читалось бы как ID. */}
                          {typeof ev.metadata?.speed_kmh === 'number' && ev.metadata.speed_kmh > 0 && (
                            <span style={{
                              fontSize: 12, fontWeight: 700, padding: '1px 7px', borderRadius: 4,
                              background: 'rgba(245,158,11,0.18)',
                              color: '#f59e0b', whiteSpace: 'nowrap',
                            }} title={ev.metadata.speed_dir === 'backward'
                              ? t('eventsPage.crossingBackward')
                              : t('eventsPage.crossingForward')}>
                              {t('eventsPage.speedKmh', { value: Math.round(ev.metadata.speed_kmh) })}
                            </span>
                          )}
                        </span>
                      </td>
                      <td>
                        <span style={{
                          color: ev.confidence > 0.7 ? 'var(--success)' : ev.confidence > 0.4 ? 'var(--warning)' : 'var(--danger)',
                          fontWeight: 600,
                        }}>
                          {(ev.confidence * 100).toFixed(0)}%
                        </span>
                      </td>
                      <td style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                        {ev.camera_name || ev.camera_id.slice(0, 8)}
                      </td>
                      {/* Описание кадра зрячей моделью. Появляется через
                          секунды-десятки секунд после события, поэтому в
                          таблице оно может быть пустым: это нормальное
                          состояние, а не ошибка. */}
                      <td style={{ maxWidth: 320, fontSize: 12, color: 'var(--text-secondary)' }}>
                        {ev.caption ? (
                          <span title={ev.caption} style={{ fontStyle: 'italic' }}>
                            {ev.caption}
                          </span>
                        ) : null}
                        {/* Признаки машины (марка, кузов, цвет, ракурс) есть
                            сразу — их считает движок атрибутики вместе с
                            номером, а не зрячая модель. Раньше они выводились
                            только в окне снимка, и в журнале событие о номере
                            выглядело как «Описание: —», хотя база знала про
                            машину всё. */}
                        {vehicleText && (
                          <div style={{ marginTop: ev.caption ? 2 : 0, fontWeight: 500 }}>
                            <span style={{ color: 'var(--text-secondary)' }}>
                              {t('eventsPage.vehicle')}:{' '}
                            </span>
                            {vehicleText}
                          </div>
                        )}
                        {!ev.caption && !vehicleText && '—'}
                      </td>
                      <td>
                        {/* Снимок отдаётся отдельным эндпоинтом: <img> не может
                            передать заголовок Authorization, поэтому токен в query.
                            Клик открывает кадр в полном размере. */}
                        {hasSnapshot(ev) ? (
                          <img
                            src={snapshotSrc(ev.id)}
                            alt={t('eventsPage.snapshotAlt')}
                            loading="lazy"
                            onClick={() => setPreview(ev)}
                            onError={(e) => { (e.target as HTMLImageElement).style.display = 'none' }}
                            style={{
                              width: 120, height: 68, borderRadius: 4, objectFit: 'cover',
                              border: '1px solid var(--border)', cursor: 'pointer',
                            }}
                          />
                        ) : (
                          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>—</span>
                        )}
                      </td>
                      <td>
                        {/* Замок и корзина: защита от автоочистки и ручное
                            удаление. У защищённого события корзина
                            неактивна — сервер всё равно ответит 409. */}
                        <div style={{ display: 'flex', gap: 6 }}>
                          <button
                            className="btn btn-outline btn-sm"
                            disabled={busyId === ev.id}
                            onClick={() => void toggleProtect(ev)}
                            title={ev.protected
                              ? t('eventsPage.unprotect')
                              : t('eventsPage.protect')}
                          >
                            {ev.protected ? <Lock size={14} /> : <LockOpen size={14} />}
                          </button>
                          <button
                            className="btn btn-outline btn-sm"
                            disabled={busyId === ev.id || ev.protected}
                            onClick={() => void removeEvent(ev)}
                            title={ev.protected
                              ? t('eventsPage.protectedHint')
                              : t('eventsPage.delete')}
                          >
                            <Trash2 size={14} />
                          </button>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {preview && (
        <SnapshotModal
          event={preview}
          busy={busyId === preview.id}
          onToggleProtect={(ev) => void toggleProtect(ev)}
          onDelete={(ev) => void removeEvent(ev)}
          onClose={() => setPreview(null)}
        />
      )}

      {/* Пагинация */}
      {totalPages > 1 && (
        <div style={{ display: 'flex', justifyContent: 'center', gap: 8, marginTop: 20 }}>
          <button className="btn btn-outline btn-sm" disabled={page <= 1} onClick={() => setPage(page - 1)}>
            {t('eventsPage.back')}
          </button>
          <span style={{ padding: '6px 12px', fontSize: 14, color: 'var(--text-secondary)' }}>
            {page} / {totalPages}
          </span>
          <button className="btn btn-outline btn-sm" disabled={page >= totalPages} onClick={() => setPage(page + 1)}>
            {t('eventsPage.forward')}
          </button>
        </div>
      )}
    </div>
  )
}

// SnapshotModal показывает снимок события в полном размере.
//
// Рядом выводим, что именно распознано: для номеров — текст, для лиц —
// имя из справочника. Это и есть польза снимка — понять, что попало в кадр.
function SnapshotModal({ event, onClose, onToggleProtect, onDelete, busy }: {
  event: DetectionEvent
  onClose: () => void
  onToggleProtect: (ev: DetectionEvent) => void
  onDelete: (ev: DetectionEvent) => void
  busy: boolean
}) {
  const { t } = useTranslation()
  const src = snapshotSrc(event.id)
  // Текст номера детектор кладёт в метаданные события
  const plateText = (event.metadata as any)?.plate_text as string | undefined
  const trigger = (event as any).trigger_type as TriggerType | undefined

  // Атрибуты машины приходят от движка атрибутики вместе с номером.
  // Собираем строку только из того, что определено: движок отдаёт поля по
  // отдельности, и отсутствие года или цвета — нормальное состояние, а не
  // повод рисовать прочерки.
  const vehicleText = vehicleAttrsText(vehicleFromMetadata(event.metadata))

  return (
    <div
      onClick={onClose}
      style={{
        position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.8)',
        display: 'flex', alignItems: 'center', justifyContent: 'center', zIndex: 1000, padding: 20,
      }}
    >
      <div
        onClick={(e) => e.stopPropagation()}
        className="card"
        style={{ maxWidth: 900, width: '100%', padding: 16 }}
      >
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
          <div>
            <h3 style={{ margin: 0, fontSize: 15 }}>
              {event.camera_name || event.camera_id.slice(0, 8)}
            </h3>
            <p style={{ margin: '2px 0 0', fontSize: 12, color: 'var(--text-secondary)' }}>
              {new Date(event.timestamp).toLocaleString()}
            </p>
          </div>
          <div style={{ display: 'flex', gap: 8 }}>
            {/* Защита и удаление — те же действия, что в строке журнала. */}
            <button
              className="btn btn-outline btn-sm"
              disabled={busy}
              onClick={() => onToggleProtect(event)}
              title={event.protected
                ? t('eventsPage.unprotect')
                : t('eventsPage.protect')}
            >
              {event.protected ? <Lock size={14} /> : <LockOpen size={14} />}
            </button>
            <button
              className="btn btn-outline btn-sm"
              disabled={busy || event.protected}
              onClick={() => onDelete(event)}
              title={event.protected
                ? t('eventsPage.protectedHint')
                : t('eventsPage.delete')}
            >
              <Trash2 size={14} />
            </button>
            {/* Скачивание: ссылка та же, но с атрибутом download */}
            <a
              href={src}
              download={`snapshot_${event.id.slice(0, 8)}.jpg`}
              className="btn btn-outline btn-sm"
              style={{ textDecoration: 'none' }}
            >
              <Download size={14} /> {t('eventsPage.download')}
            </a>
            <button className="btn btn-outline btn-sm" onClick={onClose}>
              <X size={14} />
            </button>
          </div>
        </div>

        <img
          src={src}
          alt={t('eventsPage.snapshotAlt')}
          style={{ width: '100%', borderRadius: 6, background: '#000', maxHeight: '70vh', objectFit: 'contain' }}
        />

        {/* Расшифровка результата — что именно обнаружено на кадре */}
        <div style={{ display: 'flex', gap: 16, marginTop: 12, flexWrap: 'wrap', fontSize: 13 }}>
          <span>
            <span style={{ color: 'var(--text-secondary)' }}>{t('eventsPage.inPreview')}</span>
            {event.object_class}
          </span>
          <span>
            <span style={{ color: 'var(--text-secondary)' }}>{t('eventsPage.confidence')}</span>
            {(event.confidence * 100).toFixed(0)}%
          </span>
          {plateText && (
            <span>
              <span style={{ color: 'var(--text-secondary)' }}>{t('eventsPage.plateNumber')}</span>
              <strong style={{ fontFamily: 'monospace' }}>{plateText}</strong>
            </span>
          )}
          {vehicleText && (
            <span>
              <span style={{ color: 'var(--text-secondary)' }}>{t('eventsPage.vehicle')}: </span>
              {vehicleText}
            </span>
          )}
          {event.match_type && event.match_type !== 'unknown' && (
            <span style={{ color: event.match_type === 'blocked' ? 'var(--danger)' : 'var(--success)' }}>
              {event.match_type === 'blocked' ? t('eventsPage.blocked') : t('eventsPage.fromDirectory')}
              {event.matched_name ? `: ${event.matched_name}` : ''}
            </span>
          )}
          {trigger && (
            <span style={{ color: 'var(--text-secondary)' }}>
              {t('eventsPage.trigger', { name: triggerText(t, trigger) })}
            </span>
          )}
        </div>
      </div>
    </div>
  )
}

// Описание машины в карточке события собирает общий помощник
// (utils/vehicleAttrs): то же описание показывают результаты поиска по
// архиву, и две разные сборки одного текста разошлись бы при первой правке.
