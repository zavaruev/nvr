import { useState, useEffect, useMemo, useCallback, useRef } from 'react'
import { Trans, useTranslation } from 'react-i18next'
import { useSearchParams } from 'react-router-dom'
import {
  eventsAPI, recordingsAPI, camerasAPI, archiveAPI, audioAPI, savedSearchAPI, recordersAPI,
  type Recorder, type RecorderChannel,
  type CalendarDay, type TimelineItem, type Camera, type DetectionEvent,
  type TimelineDetectionMark, type TimelineMatch, type TimelineSearchInfo,
  type SemanticMatch, type SavedSearch, type ArchiveSearchDiagnostics,
} from '../api/client'
import ArchivePlayer from '../components/ArchivePlayer'
import { useToast } from '../context/ToastContext'
import { vehicleAttrsText, vehicleFromApi } from '../utils/vehicleAttrs'
import {
  Calendar, ChevronLeft, ChevronRight, Play, Loader2, Film, Clock,
  X, Video, Search, RotateCcw, Bell, Save, HardDrive, Mic,
} from 'lucide-react'

/**
 * Ширина шкалы задаётся в долях контейнера (zoom * 100%), а не в пикселях.
 *
 * Раньше шкала была фиксированной (1440 px = пиксель на минуту при масштабе 1) и
 * на окнах уже 1440 px уходила в горизонтальную прокрутку уже при масштабе 1.0x.
 * Теперь при 1.0x она заполняет карточку, а увеличение даёт прокрутку внутри неё.
 * Минимальная ширина нужна, чтобы на узком экране шкала не сжималась до пары
 * пикселей: вместо этого она прокручивается внутри своей обёртки.
 */
const TIMELINE_MIN_WIDTH = 720

/** Пределы масштаба шкалы. */
const ZOOM_MIN = 0.5
const ZOOM_MAX = 24

/**
 * Сколько камер можно смотреть одновременно.
 *
 * Упираемся в аппаратную поддержку браузера: каждый поток декодируется
 * отдельно, и при 8-9 одновременных 4K-клипах видео начинает рассыпаться
 * даже на мощной машине. Четыре дорожки — безопасный предел.
 */
const MAX_TRACKS = 4

/**
 * Ключ, под которым страница запоминает выбор оператора.
 *
 * Шкала дня — рабочий инструмент на всю смену: вкладку обновляют (или
 * браузер её перезагружает), и каждый раз заново выбирать камеру и
 * источник архива — лишняя работа. Храним только это: дату и фильтры
 * оператор задаёт осознанно и от обновления страницы они не должны
 * «оживать» устаревшими.
 */
const RECORDINGS_STORAGE = 'nvr.recordings.choice'

/** Что запомнили с прошлого раза: выбранные камеры и источник архива. */
function loadRecordingsChoice(): { cameras: string[]; source: 'local' | 'recorder' } {
  try {
    const raw = localStorage.getItem(RECORDINGS_STORAGE)
    if (!raw) return { cameras: [], source: 'local' }
    const parsed = JSON.parse(raw) as { cameras?: unknown; source?: unknown }
    const cameras = Array.isArray(parsed.cameras)
      ? parsed.cameras.filter((id): id is string => typeof id === 'string').slice(0, MAX_TRACKS)
      : []
    return {
      cameras,
      source: parsed.source === 'recorder' ? 'recorder' : 'local',
    }
  } catch {
    // Приватный режим или испорченное значение: начинаем с чистого листа.
    return { cameras: [], source: 'local' }
  }
}

/**
 * Кнопка-чип разобранного условия поиска.
 *
 * Клик снимает условие (сервер не применяет этот фильтр) — так «person · red»
 * можно превратить в «любой красный» или «любой person», не переписывая
 * запрос вручную.
 */
const chipStyle: React.CSSProperties = {
  padding: '2px 8px',
  borderRadius: 10,
  border: '1px solid var(--border)',
  background: 'var(--input-bg, #12141a)',
  color: 'var(--text, #e6e8eb)',
  fontSize: 11,
  cursor: 'pointer',
  lineHeight: 1.6,
}

/**
 * Объяснение результата поиска по смыслу.
 *
 * Пустая выдача без объяснения читается как поломка. Здесь видно, чем
 * разобрана фраза (модель или словарь), сколько событий было в периоде,
 * у скольких есть вектор кадра и какое лучшее сходство — то есть на каком
 * шаге поиск «остановился». Если дело в пороге, рядом есть кнопка,
 * которая повторяет запрос с порогом пониже.
 */
// SemanticMode сообщает, каким режимом поиск ответил на самом деле.
//
// Смысловая и словарная части работают независимо: если векторная выдача
// пуста (нет векторов, сходство ниже порога, модель занята), ответ приходит
// только по словам. Раньше оператор видел кадры и не знал об этом — он
// писал «женщина в красном платье», получал подборку по классу person и
// считал, что поиск врёт. Одно слово в интерфейсе снимает этот класс
// жалоб.
function semanticMode(diag: ArchiveSearchDiagnostics): 'semantic' | 'mixed' | 'words' {
  if (diag.vector_hits > 0) {
    return diag.lexical_hits > 0 ? 'mixed' : 'semantic'
  }
  return 'words'
}

// semanticWordsReason объясняет, почему смысловая часть ничего не дала.
// Возвращает ключ перевода; 'none' — объяснения нет, но режим всё равно
// надо показать.
function semanticWordsReason(diag: ArchiveSearchDiagnostics): string {
  if (diag.events_with_vectors === 0) return 'noVectors'
  if (diag.best_score > 0 && diag.best_score < diag.threshold) return 'threshold'
  return 'none'
}

function SemanticDiagnostics({ diag, minScore, onLowerThreshold, onResetThreshold }: {
  diag: ArchiveSearchDiagnostics
  minScore?: number
  onLowerThreshold: () => void
  onResetThreshold: () => void
}) {
  const { t } = useTranslation()
  const reasons = diag.reasons ?? []
  const belowThreshold = reasons.includes('below.threshold')
  const canLower = belowThreshold && diag.best_score > 0.02

  // Модель не ответила — объясняем это первым, потому что остальное
  // (словарь вместо модели) следствие.
  const modelDown = reasons.includes('lang.model_down')

  return (
    <div
      style={{
        marginBottom: 10, padding: '8px 10px', borderRadius: 8,
        border: `1px solid ${modelDown || belowThreshold ? 'var(--warning, #f59e0b)' : 'var(--border)'}`,
        background: 'var(--input-bg, #12141a)',
        fontSize: 12, lineHeight: 1.5, color: 'var(--text-secondary)',
        display: 'grid', gap: 4,
      }}
    >
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 10 }}>
        <span>
          {t('recordingsPage.diagEngine', {
            source: t(`recordingsPage.semanticParsed_${diag.engine === 'llm' ? 'llm' : 'dictionary'}`),
            ms: diag.parse_ms,
          })}
        </span>
        <span>
          {t('recordingsPage.diagWindow', {
            events: diag.window_events, vectors: diag.events_with_vectors,
          })}
        </span>
        <span>
          {t('recordingsPage.diagHits', {
            vector: diag.vector_hits, lexical: diag.lexical_hits,
          })}
        </span>
        <span>
          {t('recordingsPage.diagThreshold', {
            threshold: Math.round(diag.threshold * 100),
            best: Math.round(diag.best_score * 100),
          })}
        </span>
        <span>{t('recordingsPage.diagTime', { ms: diag.total_ms })}</span>
      </div>

      {modelDown && (
        <div style={{ color: 'var(--warning, #f59e0b)' }}>
          {t('recordingsPage.diagModelDown', {
            error: diag.parse_error || '',
            sec: Math.round((diag.llm_retry_after_ms ?? 0) / 1000),
          })}
        </div>
      )}
      {reasons.includes('window.empty') && (
        <div>{t('recordingsPage.diagWindowEmpty')}</div>
      )}
      {reasons.includes('window.no_vectors') && (
        <div>{t('recordingsPage.diagNoVectors')}</div>
      )}
      {reasons.includes('vectors.missing') && (
        <div>{t('recordingsPage.diagVectorsMissing')}</div>
      )}
      {belowThreshold && (
        <div style={{ color: 'var(--warning, #f59e0b)' }}>
          {t('recordingsPage.diagBelowThreshold', {
            best: Math.round(diag.best_score * 100),
            threshold: Math.round(diag.threshold * 100),
          })}
        </div>
      )}
      {reasons.includes('parse.nothing') && (
        <div>{t('recordingsPage.diagParseNothing')}</div>
      )}
      {reasons.includes('byname.none') && (
        <div>{t('recordingsPage.diagByNameNone')}</div>
      )}
      {reasons.includes('vehicle.none') && (
        <div>{t('recordingsPage.diagVehicleNone')}</div>
      )}

      {(canLower || minScore !== undefined) && (
        <div style={{ display: 'flex', gap: 8, marginTop: 2 }}>
          {canLower && (
            <button
              className="btn btn-outline btn-sm"
              onClick={onLowerThreshold}
              title={t('recordingsPage.diagLowerHint')}
            >
              {t('recordingsPage.diagLower', {
                threshold: Math.round(Math.max(0.05, diag.best_score - 0.05) * 100),
              })}
            </button>
          )}
          {minScore !== undefined && (
            <button className="btn btn-outline btn-sm" onClick={onResetThreshold}>
              {t('recordingsPage.diagResetThreshold', {
                threshold: Math.round((diag.threshold) * 100),
              })}
            </button>
          )}
        </div>
      )}
    </div>
  )
}

/** Цвета дорожек: по ним дорожка и её метки совпадают между собой. */
const TRACK_COLORS = ['#2f81f7', '#34c759', '#ff9f0a', '#bf5af2']

/** Цвета меток по причине записи. */
/** Цвет отметки детекции по типу события. */
const MARK_COLORS: Record<string, string> = {
  plate: '#0a84ff',
  face: '#bf5af2',
  line: '#ffd60a',
  motion: '#ff9f0a',
  object: '#34c759',
  // Речь: отметки появляются, когда в запросе есть слова, которые могли
  // прозвучать. Цвет отдельный — чтобы не путать со срабатыванием детекции.
  speech: '#0ea5e9',
}

const TRIGGER_COLORS: Record<string, string> = {
  object: '#2f81f7',
  plate: '#34c759',
  line: '#06b6d4',
  face: '#bf5af2',
  acs: '#ff9f0a',
  audio: '#ff453a',
  speech: '#0ea5e9',
  manual: '#8b98a5',
  always: '#8b98a5',
}

const TRIGGER_KEYS: Record<string, string> = {
  object: 'recordingsPage.triggers.object',
  plate: 'recordingsPage.triggers.plate',
  line: 'recordingsPage.triggers.line',
  face: 'recordingsPage.triggers.face',
  acs: 'recordingsPage.triggers.acs',
  audio: 'recordingsPage.triggers.audio',
  speech: 'recordingsPage.triggers.speech',
  speed: 'recordingsPage.triggers.speed',
  manual: 'recordingsPage.triggers.manual',
  always: 'recordingsPage.triggers.always',
}

/**
 * Язык для показа дат, месяцев и дней недели.
 *
 * Названия берём у браузера, а не из своих списков: в китайском месяцы и
 * дни недели выглядят иначе, и держать рядом с кодом ещё четыре набора
 * названий — лишнее место, где они разойдутся.
 */
function dateLocale(lang: string): string {
  if (lang.startsWith('zh')) return 'zh-CN'
  if (lang.startsWith('ko')) return 'ko-KR'
  if (lang.startsWith('en')) return 'en-US'
  return 'ru-RU'
}

/** Дни недели понедельник–воскресенье на выбранном языке. */
function weekdayNames(locale: string): string[] {
  // 1 января 2024 года — понедельник, поэтому отсчёт начинается с него.
  const monday = new Date(2024, 0, 1)
  return Array.from({ length: 7 }, (_, i) =>
    new Intl.DateTimeFormat(locale, { weekday: 'short' }).format(
      new Date(monday.getFullYear(), monday.getMonth(), monday.getDate() + i),
    ))
}

/** Высота одной дорожки на шкале, пикселей. */
const TRACK_HEIGHT = 34

/** Форматирует секунды в «2 ч 15 мин». */
function formatDuration(seconds: number, t: (key: string, opts?: any) => string): string {
  const totalMinutes = Math.round(seconds / 60)
  if (totalMinutes < 60) return t('recordingsPage.durationMin', { count: totalMinutes })
  const h = Math.floor(totalMinutes / 60)
  const m = totalMinutes % 60
  return m > 0
    ? t('recordingsPage.durationHourMin', { hours: h, minutes: m })
    : t('recordingsPage.durationHour', { count: h })
}

/** Сегодняшняя дата в формате YYYY-MM-DD по местному времени. */
function todayIso(): string {
  const d = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
}

/**
 * «ЧЧ:ММ» → минуты от полуночи.
 *
 * Возвращает null для пустой или неверной строки: тогда граница окна
 * не задана и фильтр по времени не применяется. Проверяем формат здесь,
 * а не полагаемся на сервер: поле ввода времени можно очистить, и пустое
 * значение должно означать «без ограничения», а не «с полуночи».
 */
function clockMinutes(value: string): number | null {
  const matched = /^(\d{1,2}):(\d{2})$/.exec(value.trim())
  if (!matched) return null
  const hours = Number(matched[1])
  const minutes = Number(matched[2])
  if (hours > 24 || minutes > 59 || (hours === 24 && minutes !== 0)) return null
  return hours * 60 + minutes
}

/**
 * Подходит ли событие под свободный запрос.
 *
 * Повторяет правило сервера (см. backend/…/archive_search.go): запрос
 * разбирается в классы объектов, а остаток ищется «содержит» по классу,
 * номеру и имени из справочника. На клиенте это нужно для плеера: события
 * короткой записи уже загружены, и второй запрос за ними не оправдан.
 */
function matchesArchiveQuery(ev: DetectionEvent, query: string, classes: string[]): boolean {
  const needle = query.trim().toLowerCase()
  if (!needle) return true

  const objectClass = (ev.object_class || '').toLowerCase()
  if (classes.includes(objectClass)) return true

  const plate = String(ev.metadata?.plate_text || '').toLowerCase()
  const name = (ev.matched_name || '').toLowerCase()
  return objectClass.includes(needle) || plate.includes(needle) || name.includes(needle)
}

/**
 * Имя файла для сохранения.
 *
 * Включает камеру, дату и время начала: при экспорте нескольких
 * клипов подряд имена по одному лишь id невозможно различить.
 */
function clipFileName(cameraName: string, startIso: string, fallback: string): string {
  const d = new Date(startIso)
  const pad = (n: number) => String(n).padStart(2, '0')
  const date = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
  const time = `${pad(d.getHours())}-${pad(d.getMinutes())}-${pad(d.getSeconds())}`
  const cam = (cameraName || fallback).replace(/[\\/:*?"<>|]/g, '_')
  return `${cam}_${date}_${time}.mp4`
}

/** Дорожка — одна камера на шкале дня. */
interface Track {
  cameraID: string
  cameraName: string
  color: string
  items: TimelineItem[]
  loading: boolean
}

interface DayCell {
  day: number
  date: string
  hasRecords: boolean
  info?: CalendarDay
}
export default function RecordingsPage() {
  const toast = useToast()
  const { t, i18n } = useTranslation()

  const locale = dateLocale(i18n.language)
  // Обёртки над модульными функциями: компоненту нужны язык и перевод,
  // а эти значения меняются вместе с языком интерфейса.
  const fmtTime = (iso: string) => new Date(iso).toLocaleTimeString(locale, { hour12: false })
  const fmtDuration = (seconds: number) => formatDuration(seconds, t)
  const triggerLabel = (key: string) => (TRIGGER_KEYS[key] ? t(TRIGGER_KEYS[key]) : key)
  const weekdayNamesList = useMemo(() => weekdayNames(locale), [locale])

  const now = new Date()
  const [year, setYear] = useState(now.getFullYear())
  const [month, setMonth] = useState(now.getMonth() + 1)

  // Название месяца берём у браузера, как и дни недели: в китайском и
  // корейском они выглядят иначе, чем в русском списке названий.
  const monthName = useMemo(
    () => new Intl.DateTimeFormat(locale, { month: 'long' }).format(new Date(year, month - 1, 1)),
    [locale, year, month],
  )
  const [days, setDays] = useState<CalendarDay[]>([])
  const [loadingCalendar, setLoadingCalendar] = useState(false)

  const [selectedDate, setSelectedDate] = useState<string>(todayIso())

  const [cameras, setCameras] = useState<Camera[]>([])

  /**
   * Выбранные камеры. Пустой список означает «все камеры в одну дорожку» —
   * так выглядит архив по умолчанию, когда оператор ещё ничего не выбрал.
   */
  const [storedChoice] = useState(loadRecordingsChoice)
  const [selected, setSelected] = useState<string[]>(storedChoice.cameras)
  const [tracks, setTracks] = useState<Track[]>([])

  /**
   * Источник архива: наш (MinIO) или диск подключённого регистратора.
   *
   * У регистратора свой архив на своём диске, и живёт он по часам
   * устройства: записи ищутся его протоколом, а не в нашей базе.
   * Переключатель показывается только для камеры, заведённой по каналу
   * регистратора, — у остальных второго источника просто нет.
   */
  const [archiveSource, setArchiveSource] = useState<'local' | 'recorder'>(storedChoice.source)
  // Загружен ли список регистраторов (см. эффект ниже).
  const [recordersLoaded, setRecordersLoaded] = useState(false)
  const [recorders, setRecorders] = useState<Recorder[]>([])

  // Запоминаем выбор между загрузками страницы (см. loadRecordingsChoice).
  useEffect(() => {
    try {
      localStorage.setItem(
        RECORDINGS_STORAGE,
        JSON.stringify({ cameras: selected, source: archiveSource }),
      )
    } catch {
      // Приватный режим или переполненное хранилище — просто не запомнили.
    }
  }, [selected, archiveSource])

  // Список регистраторов нужен только для переключателя источника: если
  // ни одна камера не с регистратора, страница работает как раньше.
  //
  // Признак «список уже пришёл» нужен отдельно: до него мы ещё не знаем,
  // заведена ли выбранная камера с регистратора, и сбрасывать сохранённый
  // оператором источник архива было бы рано.
  useEffect(() => {
    let cancelled = false
    recordersAPI.list()
      .then((res) => { if (!cancelled) setRecorders(res.data || []) })
      .catch(() => { /* без регистраторов архив работает как прежде */ })
      .finally(() => { if (!cancelled) setRecordersLoaded(true) })
    return () => { cancelled = true }
  }, [])

  /**
   * Режим показа камер: все в одной дорожке или только выбранные.
   *
   * Отдельный переключатель, а не «пустой выбор = все»: оператору нужно
   * видеть, что именно он сейчас смотрит. В режиме «выбранные» пустой
   * список — это не «все камеры», а «ничего не выбрано», и подменить одно
   * другим значило бы показать не то, что человек попросил.
   */
  const [cameraMode, setCameraMode] = useState<'all' | 'selected'>(
    storedChoice.cameras.length > 0 ? 'selected' : 'all',
  )

  // Окно внутри суток. Пустой период — весь день: поле времени можно
  // очистить, и это должно означать «без ограничения», а не «с полуночи».
  const [timeFrom, setTimeFrom] = useState('')
  const [timeTo, setTimeTo] = useState('')

  // Поиск по объектам — заготовка умного поиска по архиву.
  //
  // Поле и применённый запрос — разные состояния: запрос уходит на сервер
  // по кнопке или Enter. Иначе каждое нажатие клавиши перезапрашивало бы
  // сутки записей и шкала мигала бы на каждом символе.
  const [searchInput, setSearchInput] = useState('')
  const [searchQuery, setSearchQuery] = useState('')

  /**
   * Режим поиска: по словам или по смыслу.
   *
   * «По словам» ищет точные совпадения по классу, номеру и имени из
   * справочника — быстро и предсказуемо. «По смыслу» сравнивает запрос
   * с векторами кадров и находит «красную машину», хотя в базе нет такого
   * текста. Два разных инструмента, и оператор должен видеть, каким
   * пользуется: результаты у них разные.
   */
  const [searchMode, setSearchMode] = useState<'text' | 'semantic'>('text')
  // Сохранённые поиски: «сообщи, если появится красная машина».
  const [savedSearches, setSavedSearches] = useState<SavedSearch[]>([])
  const [savedSaving, setSavedSaving] = useState(false)
  // Порог сходства для смыслового сохранённого поиска. 0.2 — значение по
  // умолчанию: у верного класса косинус около 0.23, у случайного кадра —
  // ниже 0.15. Меньше — больше срабатываний, больше — только точные.
  const [savedMinScore, setSavedMinScore] = useState('0.2')

  const [semanticResults, setSemanticResults] = useState<SemanticMatch[]>([])
  const [semanticLoading, setSemanticLoading] = useState(false)
  const [semanticError, setSemanticError] = useState('')
  // Сервер искал без учёта цвета: совпадений по нему не нашлось.
  const [semanticColorRelaxed, setSemanticColorRelaxed] = useState(false)
  // То же по марке машины: распознана она далеко не у всех событий.
  const [semanticVehicleRelaxed, setSemanticVehicleRelaxed] = useState(false)
  // Кто разобрал фразу: модель или словарь.
  const [semanticParsedBy, setSemanticParsedBy] = useState<'llm' | 'dictionary' | ''>('')
  // Диагностика последнего поиска: чем разобрана фраза, сколько событий
  // в окне, какое лучшее сходство. По ней объясняем пустую выдачу.
  const [semanticDiag, setSemanticDiag] = useState<ArchiveSearchDiagnostics | null>(null)
  // Порог сходства, который оператор понизил вручную («показать похожее»).
  const [semanticMinScore, setSemanticMinScore] = useState<number | undefined>(undefined)
  // Какие условия применил сервер и какие оператор снял вручную.
  const [semanticParsed, setSemanticParsed] = useState<{
    classes: string[]; colors: string[]; vehicle: string[]
  }>({
    classes: [], colors: [], vehicle: [],
  })
  const [semanticDrop, setSemanticDrop] = useState<string[]>([])
  // За сколько дней искать. Вопрос «когда была чёрная машина» почти никогда
  // не укладывается в одни сутки, поэтому в режиме «по смыслу» период
  // выбирается явно, а не берётся из выбранного дня архива.
  const [semanticDays, setSemanticDays] = useState(1)

  // Период поиска: последний день включён, отсчёт идёт от выбранной даты.
  const semanticPeriod = useMemo(() => {
    const end = selectedDate
    const start = new Date(`${selectedDate}T00:00:00`)
    start.setDate(start.getDate() - (semanticDays - 1))
    const pad = (n: number) => String(n).padStart(2, '0')
    const from = `${start.getFullYear()}-${pad(start.getMonth() + 1)}-${pad(start.getDate())}`
    return { from, to: end }
  }, [selectedDate, semanticDays])

  // Границы окна в долях суток (0..1) — приходят с сервера вместе с
  // записями, по ним шкала затемняет исключённое время.
  const [timeWindow, setTimeWindow] = useState<{ from: number; to: number }>({ from: 0, to: 1 })
  // Записи, внутри которых нашлись подходящие события.
  const [matches, setMatches] = useState<TimelineMatch[]>([])
  // Как сервер понял свободный запрос: классы и проигнорированные слова.
  const [searchInfo, setSearchInfo] = useState<TimelineSearchInfo | null>(null)

  const [zoom, setZoom] = useState(1)
  // Плеер: запись, цвет дорожки и — при переходе из уведомления — секунда,
  // с которой начать просмотр.
  const [playing, setPlaying] = useState<{ item: TimelineItem; color: string; startAt?: number } | null>(null)
  // Отдаёт ли регистратор ссылки на воспроизведение своих записей. У XM
  // (DVRIP) их нет: записи в шкале есть, а посмотреть их нельзя — тогда
  // честнее сказать об этом, чем открыть плеер и показать ошибку.
  const [recorderPlayback, setRecorderPlayback] = useState(true)
  // Счётчик перезагрузки дня: после удаления записи или смены защиты шкалу
  // надо перечитать — иначе удалённый клип остался бы нарисованным.
  const [reloadToken, setReloadToken] = useState(0)
  // Над записью идёт запрос (защита или удаление): кнопки в плеере неактивны.
  const [clipBusy, setClipBusy] = useState(false)

  const timelineRef = useRef<HTMLDivElement>(null)
  // Блок плеера: при переходе из уведомления его надо показать оператору,
  // иначе автозапуск случится ниже экрана и останется незамеченным.
  const playerRef = useRef<HTMLDivElement | null>(null)
  // Детекции за время выбранной записи. Запрашиваем один раз: их немного,
  // а по ходу воспроизведения остаётся показать нужные.
  const [archiveEvents, setArchiveEvents] = useState<DetectionEvent[]>([])
  // Какие детекции подсвечивать на шкале: 'none' — не подсвечивать,
  // 'all' — все типы, иначе конкретный тип (plate, face, line, object).
  const [detectionFilter, setDetectionFilter] = useState('all')
  // Вид записи: все, только по детекции или только постоянные.
  //
  // Отдельный фильтр от типа детекции: это разные вопросы. Первый —
  // «какие записи показывать» (их немного), второй — «где внутри суток
  // были события» (тысячи отметок). Смешивать их в одном списке значило
  // бы заставить оператора выбирать между ними.
  const [recordKind, setRecordKind] = useState<'all' | 'events' | 'always'>('all')
  // Отметки детекций за день: приходят вместе с записями дня.
  const [detectionMarks, setDetectionMarks] = useState<TimelineDetectionMark[]>([])

  /**
   * Переход из уведомления.
   *
   * В сообщении о событии есть ссылка вида
   * `/recordings?date=2026-10-31&cameras=<id>,<id>&from_time=14:02&to_time=14:05&t=14:03:20`.
   * Оператор нажимает её из мессенджера и должен сразу увидеть нужную
   * минуту архива, а не искать её руками. Параметры читаем один раз при
   * открытии: дальше страницей управляет сам оператор, и перезаписывать
   * его выбор из адреса было бы неверно.
   */
  const [searchParams, setSearchParams] = useSearchParams()
  const deepLinkApplied = useRef(false)

  /**
   * Секунда события из ссылки — от полуночи выбранных суток.
   *
   * Отдельное состояние, а не сразу открытие плеера: записи дня ещё не
   * загружены, и открывать пока нечего. Когда дорожки придут, по этой
   * секунде найдётся запись и плеер откроется сам.
   */
  const [deepTarget, setDeepTarget] = useState<number | null>(null)

  useEffect(() => {
    if (deepLinkApplied.current) return
    deepLinkApplied.current = true

    const date = searchParams.get('date')
    const cams = searchParams.get('cameras')
    const from = searchParams.get('from_time')
    const to = searchParams.get('to_time')
    if (!date && !cams && !from && !to) return

    // Дату берём только в формате ГГГГ-ММ-ДД: остальное — мусор в адресе,
    // и подставлять его в запрос к архиву нельзя.
    if (date && /^\d{4}-\d{2}-\d{2}$/.test(date)) {
      setSelectedDate(date)
      const d = new Date(date + 'T00:00:00')
      if (!Number.isNaN(d.getTime())) {
        setYear(d.getFullYear())
        setMonth(d.getMonth() + 1)
      }
      // Открытый плеер принадлежит прошлой дате — закрываем, иначе он
      // останется играть над новым днём.
      setPlaying(null)
    }
    if (cams) {
      const ids = cams.split(',').map((s) => s.trim()).filter(Boolean).slice(0, MAX_TRACKS)
      if (ids.length > 0) {
        setSelected(ids)
        setCameraMode('selected')
      }
    }
    if (from && /^\d{2}:\d{2}$/.test(from)) setTimeFrom(from)
    if (to && /^\d{2}:\d{2}$/.test(to)) setTimeTo(to)

    // Точный момент события. Если его нет (старые ссылки), берём начало
    // окна — лучше открыть запись с его начала, чем не открыть вовсе.
    const at = searchParams.get('t')
    const stamp = at && /^\d{2}:\d{2}(:\d{2})?$/.test(at) ? at : (from || '')
    if (/^\d{2}:\d{2}(:\d{2})?$/.test(stamp)) {
      const [hh, mm, ss] = stamp.split(':').map(Number)
      setDeepTarget(hh * 3600 + mm * 60 + (ss || 0))
    }

    // Адрес чистим: обновление страницы не должно возвращать оператора
    // к тому же окну и затирать то, что оператор выбрал после.
    setSearchParams({}, { replace: true })
  }, [searchParams, setSearchParams])

  // Справочник камер для панели выбора.
  useEffect(() => {
    let cancelled = false
    camerasAPI.list()
      .then((res) => {
        if (cancelled) return
        const list = res.data || []
        setCameras(list)
        // Камеру могли удалить, пока страница была закрыта: её идентификатор
        // в памяти браузера уже ничего не значит.
        setSelected((prev) => {
          if (prev.length === 0) return prev
          const known = new Set(list.map((c) => c.id))
          const kept = prev.filter((id) => known.has(id))
          return kept.length === prev.length ? prev : kept
        })
      })
      .catch(() => {})
    return () => { cancelled = true }
  }, [])

  /**
   * Список камер для запроса.
   *
   * В режиме «все камеры» список пуст: сервер вернёт записи всех камер,
   * а шкала сведёт их в одну дорожку. Строка в useMemo стабилизирует
   * зависимость эффекта: массив сравнивался бы по ссылке и перезапускал
   * загрузку на каждом рендере.
   */
  const camerasKey = useMemo(
    () => (cameraMode === 'selected' && selected.length > 0 ? selected.join(',') : ''),
    [cameraMode, selected],
  )

  // Камера → регистратор и канал, с которых она заведена.
  const recorderLink = useMemo(() => {
    const map = new Map<string, { recorder: Recorder; channel: RecorderChannel }>()
    for (const rec of recorders) {
      for (const ch of rec.channels || []) {
        if (ch.camera_id) map.set(ch.camera_id, { recorder: rec, channel: ch })
      }
    }
    return map
  }, [recorders])

  // Источник архива регистратора доступен только одной выбранной камере:
  // у «всех камер в одной дорожке» один источник выбрать нельзя.
  const recorderSource = selected.length === 1 ? recorderLink.get(selected[0]) : undefined

  // Выбор сбрасывается, как только камера перестала быть камерой
  // регистратора: иначе шкала осталась бы пустой без объяснения. Но только
  // когда список регистраторов уже пришёл: до него связей мы не знаем.
  useEffect(() => {
    if (!recordersLoaded) return
    if (!recorderSource && archiveSource === 'recorder') setArchiveSource('local')
  }, [recordersLoaded, recorderSource, archiveSource])

  // Дни месяца, в которые есть записи.
  //
  // Пересчитываем вместе с фильтрами: календарь — часть того же запроса
  // к архиву, и подсветка дней должна отвечать на вопрос «где есть
  // подходящие записи», а не «где есть хоть что-нибудь».
  useEffect(() => {
    let cancelled = false

    const load = async () => {
      setLoadingCalendar(true)
      try {
        const res = await recordingsAPI.calendar({
          year, month,
          cameras: camerasKey || undefined,
          from_time: timeFrom.trim() || undefined,
          to_time: timeTo.trim() || undefined,
          detection_class: detectionFilter === 'all' || detectionFilter === 'none'
            ? undefined
            : detectionFilter,
          q: searchQuery || undefined,
        })
        if (!cancelled) setDays(res.data.days || [])
      } catch {
        if (!cancelled) toast.error(t('recordingsPage.calendarFailed'))
      } finally {
        if (!cancelled) setLoadingCalendar(false)
      }
    }

    load()
    return () => { cancelled = true }
  }, [year, month, camerasKey, timeFrom, timeTo, detectionFilter, searchQuery, toast, t])

  /**
   * Загрузка записей дня по каждой выбранной камере.
   *
   * Запросы идут параллельно и независимо: пока одна камера отвечает,
   * остальные дорожки уже нарисованы. Ошибка одной камеры не должна
   * скрывать данные по другим, поэтому падение попадает в дорожку,
   * а не в общий стейт.
   */
  useEffect(() => {
    let cancelled = false

    const load = async () => {
      const names = new Map(cameras.map((c) => [c.id, c.name]))
      const ids = camerasKey ? camerasKey.split(',') : ['']

      // Архив на диске регистратора: записи отдаёт само устройство, а не
      // наша база, поэтому и запрос другой. Показываем только выбранную
      // камеру — у «всех камер в одной дорожке» источника не выбрать.
      if (archiveSource === 'recorder' && recorderSource && ids.length === 1 && ids[0]) {
        const camID = ids[0]
        const camName = names.get(camID) || t('recordingsPage.cameraFallback')
        setTracks([{
          cameraID: camID, cameraName: camName, color: TRACK_COLORS[0],
          items: [], loading: true,
        }])
        try {
          const res = await recordersAPI.timeline(
            recorderSource.recorder.id, recorderSource.channel.number, selectedDate,
          )
          const dayStart = new Date(`${selectedDate}T00:00:00`).getTime()
          const dayMs = 86400000
          const items: TimelineItem[] = (res.data.items || []).map((it) => {
            const start = new Date(it.start_time).getTime()
            const end = new Date(it.end_time).getTime()
            return {
              id: it.id,
              camera_id: camID,
              camera_name: camName,
              start_time: it.start_time,
              end_time: it.end_time,
              trigger_type: 'recorder',
              trigger_detail: it.file,
              file_path: `dvr:${recorderSource.recorder.id}:${recorderSource.channel.number}:${it.file}`,
              start_ratio: Math.max(0, (start - dayStart) / dayMs),
              end_ratio: Math.min(1, (end - dayStart) / dayMs),
            }
          })
          if (!cancelled) {
            setRecorderPlayback(res.data.playback !== false)
            setTracks([{
              cameraID: camID, cameraName: camName, color: TRACK_COLORS[0],
              items, loading: false,
            }])
            // Пустой список с пояснением — не сбой: например, на
            // регистраторе нет диска. Сказать об этом важнее, чем
            // показать пустую шкалу без объяснений.
            if (res.data.note) toast.info(res.data.note)
          }
        } catch (err: any) {
          if (!cancelled) {
            setTracks([{
              cameraID: camID, cameraName: camName, color: TRACK_COLORS[0],
              items: [], loading: false,
            }])
            toast.error(err.response?.data?.error || t('recordingsPage.recorderFailed'))
          }
        }
        return
      }

      // Сразу показываем дорожки в состоянии загрузки — оператор видит,
      // что запрос ушёл, вместо пустого места.
      setTracks(ids.map((id, idx) => ({
        cameraID: id,
        cameraName: id ? (names.get(id) || t('recordingsPage.cameraFallback')) : t('recordingsPage.allCameras'),
        color: TRACK_COLORS[idx % TRACK_COLORS.length],
        items: [],
        loading: true,
      })))

      // Отметки детекций собираем со всех дорожек.
      //
      // Раньше они брались только из ответа со списком всех камер (когда
      // камера не выбрана): при выборе одной камеры сервер присылал отметки
      // только по ней, а их молча отбрасывали — и шкала дня оставалась
      // пустой, хотя события были. На постоянной записи это особенно
      // заметно: у неё нет клипов-событий, и отметки на шкале — единственный
      // способ увидеть, что внутри записи было событие.
      const marksMap = new Map<string, TimelineDetectionMark>()
      // Найденные записи собираем по всем дорожкам: каждая отвечает за свою
      // камеру, а оператору нужен один общий список совпадений.
      const matchMap = new Map<string, TimelineMatch>()
      let windowInfo: { from: number; to: number } | null = null
      let info: TimelineSearchInfo | null = null

      const results = await Promise.all(ids.map(async (id, idx) => {
        let items: TimelineItem[] = []
        try {
          const res = await recordingsAPI.timeline({
            date: selectedDate,
            camera_id: id || undefined,
            // Окно внутри суток: «с 08:00 по 12:00». Пустые значения
            // не передаём — сервер сам возьмёт весь день.
            from_time: timeFrom.trim() || undefined,
            to_time: timeTo.trim() || undefined,
            // Подсветка на шкале: без фильтра сервер считает все типы,
            // с фильтром — только выбранный. Считает он, а не браузер:
            // за сутки событий тысячи, и выгружать их ради отметок нельзя.
            detection_class: detectionFilter === 'all' || detectionFilter === 'none'
              ? undefined
              : detectionFilter,
            // Свободный запрос («машина», «кот», «А123»).
            q: searchQuery || undefined,
          })
          items = res.data.items || []
          for (const m of res.data.detections || []) {
            marksMap.set(`${m.camera_id}|${m.kind}|${m.start_ratio}|${m.end_ratio}`, m)
          }
          for (const match of res.data.matches || []) {
            const known = matchMap.get(match.recording_id)
            if (!known) {
              matchMap.set(match.recording_id, match)
            } else {
              // Совпадение может прийти из нескольких запросов, если
              // камеры выбраны по одной: суммируем события, чтобы счётчик
              // на клипе не зависел от порядка ответов.
              known.count += match.count
              known.kinds = Array.from(new Set([...known.kinds, ...match.kinds]))
              known.object_classes = Array.from(new Set([...known.object_classes, ...match.object_classes]))
              if (match.first_time < known.first_time) known.first_time = match.first_time
              if (match.last_time > known.last_time) known.last_time = match.last_time
            }
          }
          if (res.data.window) {
            windowInfo = { from: res.data.window.from_ratio, to: res.data.window.to_ratio }
          }
          if (res.data.search) info = res.data.search
        } catch {
          items = []
        }
        return {
          cameraID: id,
          cameraName: id ? (names.get(id) || t('recordingsPage.cameraFallback')) : t('recordingsPage.allCameras'),
          color: TRACK_COLORS[idx % TRACK_COLORS.length],
          items,
          loading: false,
        }
      }))

      if (!cancelled) {
        setTracks(results)
        setDetectionMarks(detectionFilter === 'none' ? [] : Array.from(marksMap.values()))
        setMatches(Array.from(matchMap.values()))
        setSearchInfo(info)
        if (windowInfo) setTimeWindow(windowInfo)
      }
    }

    load()
    return () => { cancelled = true }
    // Имена камер читаются из замыкания: список нужен только для подписи,
    // и его обновление не должно перезапускать загрузку записей.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedDate, camerasKey, timeFrom, timeTo, searchQuery, toast, detectionFilter, reloadToken, archiveSource, recorderSource])

  /**
   * Открытие записи в момент события из уведомления.
   *
   * Суженного окна мало: за три минуты в архиве может лежать несколько
   * записей, и оператор всё равно щёлкал бы по шкале. Ищем запись, внутрь
   * которой попадает момент события, и открываем её сразу на нужной
   * секунде — ссылка из мессенджера должна приводить к самому кадру.
   *
   * Ждём, пока все дорожки загрузятся: иначе запись нашлась бы не всегда,
   * а зависело бы от того, какая камера ответила первой.
   */
  useEffect(() => {
    if (deepTarget == null) return
    if (tracks.length === 0 || tracks.some((tr) => tr.loading)) return

    const dayStart = new Date(selectedDate + 'T00:00:00').getTime()
    if (Number.isNaN(dayStart)) {
      setDeepTarget(null)
      return
    }
    const target = dayStart + deepTarget * 1000

    for (const track of tracks) {
      for (const item of track.items) {
        const start = new Date(item.start_time).getTime()
        const end = new Date(item.end_time).getTime()
        if (target >= start && target <= end) {
          setPlaying({ item, color: track.color, startAt: (target - start) / 1000 })
          setDeepTarget(null)
          // Даём React отрисовать плеер и подводим его к экрану: на телефоне
          // блок иначе остаётся под календарём, и кажется, что ничего
          // не открылось.
          setTimeout(() => {
            playerRef.current?.scrollIntoView({ block: 'start', behavior: 'smooth' })
          }, 300)
          return
        }
      }
    }

    // Записи в этот момент нет — возможно, камера не писала в архив.
    // Окно и камеру страница уже показала; повторять поиск бессмысленно.
    setDeepTarget(null)
  }, [deepTarget, tracks, selectedDate])

  /**
   * Добавить или убрать камеру из дорожек.
   *
   * Лимит проверяется внутри обновления состояния, а не по текущему
   * selected: при быстрых нажатиях несколько вызовов видят одно и то же
   * старое значение и все пролетают мимо проверки — дорожек становится
   * больше предела, а браузер перестаёт справляться с декодированием.
   */
  const toggleCamera = useCallback((id: string) => {
    let limitHit = false

    // Любое нажатие на чип переводит панель в режим «выбранные»: оператор
    // явно выбрал камеру, и продолжать показывать все — значит спорить
    // с его действием.
    setCameraMode('selected')

    setSelected((prev) => {
      if (prev.includes(id)) return prev.filter((x) => x !== id)
      if (prev.length >= MAX_TRACKS) {
        limitHit = true
        return prev
      }
      return [...prev, id]
    })

    if (limitHit) {
      toast.error(t('recordingsPage.limitReached', { count: MAX_TRACKS }))
      return
    }
    setPlaying(null)
  }, [toast, t])

  /**
   * Сетка календаря на месяц.
   *
   * Неделя начинается с понедельника: так принято здесь, и оператор
   * ищет дни по такой сетке.
   */
  const calendarCells = useMemo<DayCell[]>(() => {
    const byDate = new Map(days.map((d) => [d.date, d]))

    const first = new Date(year, month - 1, 1)
    // getDay() даёт 0 для воскресенья; приводим к понедельнику.
    const shift = (first.getDay() + 6) % 7
    const daysInMonth = new Date(year, month, 0).getDate()

    const cells: DayCell[] = []

    // Пустые ячейки до первого числа, чтобы 1-е встало под своим днём.
    for (let i = 0; i < shift; i++) {
      cells.push({ day: 0, date: '', hasRecords: false })
    }

    const pad = (n: number) => String(n).padStart(2, '0')
    for (let d = 1; d <= daysInMonth; d++) {
      const date = `${year}-${pad(month)}-${pad(d)}`
      const info = byDate.get(date)
      // День считается «с записями», если есть либо клипы, либо события:
      // при включённой детекции без записи день всё равно важен — в нём
      // была тревога, даже если клип за неё не создан.
      cells.push({
        day: d,
        date,
        hasRecords: Boolean(info && (info.count > 0 || (info.events || 0) > 0)),
        info,
      })
    }

    return cells
  }, [year, month, days])

  const shiftMonth = useCallback((delta: number) => {
    setMonth((m) => {
      const next = m + delta
      if (next < 1) {
        setYear((y) => y - 1)
        return 12
      }
      if (next > 12) {
        setYear((y) => y + 1)
        return 1
      }
      return next
    })
  }, [])

  /** Масштаб шкалы колесом мыши с зажатым Ctrl. */
  const onWheel = useCallback((e: React.WheelEvent) => {
    if (!e.ctrlKey) return
    e.preventDefault()
    setZoom((z) => {
      const next = e.deltaY < 0 ? z * 1.25 : z / 1.25
      return Math.min(ZOOM_MAX, Math.max(ZOOM_MIN, next))
    })
  }, [])

  const timelineWidth = `${zoom * 100}%`

  /** Подписи часов. При малом масштабе показываем реже, чтобы не сливались. */
  const hourMarks = useMemo(() => {
    const step = zoom < 1 ? 4 : zoom < 2 ? 2 : 1
    const marks: number[] = []
    for (let h = 0; h < 24; h += step) marks.push(h)
    return marks
  }, [zoom])

  const selectedDayInfo = days.find((d) => d.date === selectedDate)
  const allItems = useMemo(() => tracks.flatMap((t) => t.items), [tracks])
  const totalDuration = allItems.reduce((sum, i) => {
    const s = new Date(i.start_time).getTime()
    const e = new Date(i.end_time).getTime()
    return sum + (e - s) / 1000
  }, 0)

  /**
   * Активен ли отбор событий.
   *
   * От этого зависит, приглушать ли несовпавшие клипы: без фильтра
   * «совпадением» считается всё, и приглушать было бы нечего.
   */
  const filtering = searchQuery.trim() !== '' ||
    (detectionFilter !== 'all' && detectionFilter !== 'none') ||
    semanticResults.length > 0

  const matchByRecording = useMemo(
    () => new Map(matches.map((m) => [m.recording_id, m])),
    [matches],
  )

  /** Записи, внутри которых нашлись подходящие события. */
  const matchedClips = useMemo(
    () => allItems.filter((item) => matchByRecording.has(item.id)).sort(
      (a, b) => a.start_time.localeCompare(b.start_time),
    ),
    [allItems, matchByRecording],
  )

  /** Записи, в которых лежат найденные по смыслу события. */
  const semanticClipIds = useMemo(
    () => new Set(semanticResults.map((r) => r.recording_id).filter((id): id is string => Boolean(id))),
    [semanticResults],
  )

  /**
   * Готовые окна времени внутри суток.
   *
   * Части суток — самый частый запрос («что было ночью»), а вводить
   * 00:00 и 06:00 каждый раз долго. Границы — те же, что в отчётах.
   */
  const timePresets = useMemo(() => ([
    { key: 'allDay', from: '', to: '' },
    { key: 'night', from: '00:00', to: '06:00' },
    { key: 'morning', from: '06:00', to: '12:00' },
    { key: 'day', from: '12:00', to: '18:00' },
    { key: 'evening', from: '18:00', to: '' },
  ]), [])

  /** Подпись выбранного окна для заголовка шкалы. */
  const activeWindowLabel = useMemo(() => {
    if (!timeFrom && !timeTo) return ''
    return `${timeFrom || '00:00'} — ${timeTo || '24:00'}`
  }, [timeFrom, timeTo])

  /**
   * Окно задано неверно (конец не позже начала).
   *
   * Проверяем на клиенте, чтобы предупредить до запроса: сервер в этом
   * случае вернёт ошибку, а шкала покажет «нет записей» — выглядит так,
   * будто их правда нет.
   */
  const windowInvalid = useMemo(() => {
    const from = clockMinutes(timeFrom)
    const to = clockMinutes(timeTo)
    if (from === null || to === null) return false
    return to <= from
  }, [timeFrom, timeTo])

  /**
   * Запуск поиска в выбранном режиме.
   *
   * «По словам» — мгновенно: шкала сама перезапрашивает записи по
   * изменившемуся запросу. «По смыслу» — отдельный запрос: сервер просит
   * у модели вектор, сравнивает его с векторами кадров и возвращает
   * список событий со снимками.
   */
  const runSearch = useCallback(async (dropOverride?: string[]) => {
    const text = searchInput.trim()
    setSemanticError('')

    if (searchMode === 'text') {
      setSemanticResults([])
      setSearchQuery(text)
      return
    }

    if (!text) {
      setSemanticResults([])
      setSemanticDiag(null)
      return
    }

    setSemanticLoading(true)
    try {
      const res = await archiveAPI.semanticSearch({
        q: text,
        // Для одного дня остаётся date (с точным окном времени), для
        // периода — from_date/to_date: сервер считает даты включительно.
        ...(semanticDays > 1
          ? { from_date: semanticPeriod.from, to_date: semanticPeriod.to }
          : {
              date: selectedDate,
              from_time: timeFrom || undefined,
              to_time: timeTo || undefined,
            }),
        cameras: camerasKey || undefined,
        drop: (dropOverride ?? semanticDrop).join(',') || undefined,
        min_score: semanticMinScore,
      })
      setSemanticResults(res.data.results || [])
      setSemanticDiag(res.data.diagnostics ?? null)
      setSemanticColorRelaxed(Boolean(res.data.color_relaxed))
      setSemanticVehicleRelaxed(Boolean(res.data.vehicle_relaxed))
      setSemanticParsedBy(res.data.parsed_by ?? '')
      setSemanticParsed({
        classes: res.data.parsed?.classes ?? [],
        colors: res.data.parsed?.colors ?? [],
        vehicle: res.data.parsed?.vehicle ?? [],
      })
    } catch (err) {
      const status = (err as { response?: { status?: number } })?.response?.status
      setSemanticResults([])
      setSemanticDiag(null)
      // 503 — модель ещё грузится или детектор выключен. Это не поломка
      // архива, и сообщение должно говорить разное о разных случаях.
      setSemanticError(status === 503
        ? t('recordingsPage.semanticUnavailable')
        : t('recordingsPage.semanticFailed'))
    } finally {
      setSemanticLoading(false)
    }
  }, [searchInput, searchMode, selectedDate, timeFrom, timeTo, camerasKey, semanticDays, semanticPeriod, semanticDrop, semanticMinScore, t])

  /**
   * Снимает условие, выведенное сервером из фразы, и повторяет поиск.
   *
   * Условие не переписывает запрос: серверу передаётся drop=classes или
   * drop=colors, и он не применяет этот фильтр. Так «person · red» можно
   * превратить в «любой красный» или «любой person» одним кликом.
   */
  const toggleSemanticChip = useCallback((kind: 'classes' | 'colors' | 'vehicle') => {
    const next = semanticDrop.includes(kind)
      ? semanticDrop.filter((item) => item !== kind)
      : [...semanticDrop, kind]
    setSemanticDrop(next)
    if (searchInput.trim() !== '' && searchMode === 'semantic') void runSearch(next)
  }, [semanticDrop, runSearch, searchInput, searchMode])

  /**
   * Поиск событий, похожих на найденное.
   *
   * Вектором запроса становится вектор самого события, поэтому модель
   * не участвует: ответ приходит быстро и работает даже когда модель
   * занята загрузкой.
   */
  const runSimilar = useCallback(async (match: SemanticMatch) => {
    setSemanticLoading(true)
    setSemanticError('')
    try {
      const res = await archiveAPI.semanticSearch({
        similar_to: match.event_id,
        ...(semanticDays > 1
          ? { from_date: semanticPeriod.from, to_date: semanticPeriod.to }
          : { date: selectedDate, from_time: timeFrom || undefined, to_time: timeTo || undefined }),
        cameras: camerasKey || undefined,
      })
      // Само событие-образец в выдаче не нужно: оператор уже видел его.
      setSemanticResults((res.data.results || []).filter((item) => item.event_id !== match.event_id))
      setSemanticColorRelaxed(false)
      setSearchInput(`${match.object_class}${match.color ? ` · ${match.color}` : ''}`)
    } catch {
      setSemanticResults([])
      setSemanticError(t('recordingsPage.semanticFailed'))
    } finally {
      setSemanticLoading(false)
    }
  }, [selectedDate, timeFrom, timeTo, camerasKey, semanticDays, semanticPeriod, t])

  // Список сохранённых поисков: небольшой, поэтому читаем при открытии
  // страницы, без отдельного экрана настроек.
  const loadSavedSearches = useCallback(() => {
    savedSearchAPI.list()
      .then((res) => setSavedSearches(res.data.searches || []))
      .catch(() => setSavedSearches([]))
  }, [])

  useEffect(() => { loadSavedSearches() }, [loadSavedSearches])

  /**
   * Сохраняет текущий отбор как поиск.
   *
   * Критерии уходят текстом и готовыми фильтрами: сервер сам разберёт
   * «красная машина» в car+red, а если текста нет — возьмёт то, что
   * выбрано в панели.
   */
  const saveCurrentSearch = useCallback(async () => {
    const text = searchInput.trim() || searchQuery.trim()
    const chosenCameras = cameraMode === 'selected' ? selected : []

    if (!text && chosenCameras.length === 0 && detectionFilter === 'all') {
      toast.error(t('recordingsPage.savedSearchEmpty'))
      return
    }

    // Имя по умолчанию — сам запрос: его видно в списке, и оно понятно
    // без пояснений. Без текста называем по камерам.
    const name = text || (chosenCameras.length > 0
      ? `${t('recordingsPage.savedSearchCameras')}: ${chosenCameras.length}`
      : t('recordingsPage.savedSearchFilter'))

    setSavedSaving(true)
    try {
      const res = await savedSearchAPI.create({
        name,
        query_text: text,
        // В режиме «по смыслу» поиск запоминается смысловым: сравнение идёт
        // по вектору, а не только по классу и цвету. Без текста это
        // невозможно — сервер такой запрос отклонит.
        semantic: searchMode === 'semantic' && text !== '',
        // Порог имеет смысл только для смыслового поиска: у обычного
        // сравниваются точные признаки, а не косинус.
        min_score: searchMode === 'semantic' ? Number(savedMinScore) || undefined : undefined,
        detection_kinds: detectionFilter === 'all' || detectionFilter === 'none'
          ? []
          : [detectionFilter],
        camera_ids: chosenCameras,
        notify: true,
      })
      setSavedSearches((prev) => [res.data, ...prev])
      toast.success(t('recordingsPage.savedSearchSaved'))
    } catch {
      toast.error(t('recordingsPage.savedSearchFailed'))
    } finally {
      setSavedSaving(false)
    }
  }, [searchInput, searchQuery, cameraMode, selected, detectionFilter, savedMinScore, searchMode, toast, t])

  const toggleSavedNotify = useCallback(async (item: SavedSearch) => {
    const next = !item.notify
    setSavedSearches((prev) => prev.map((s) => (s.id === item.id ? { ...s, notify: next } : s)))
    try {
      await savedSearchAPI.setNotify(item.id, next)
    } catch {
      // Возвращаем как было: интерфейс не должен показывать состояние,
      // которого нет в базе.
      setSavedSearches((prev) => prev.map((s) => (s.id === item.id ? { ...s, notify: item.notify } : s)))
      toast.error(t('recordingsPage.savedSearchFailed'))
    }
  }, [toast, t])

  const removeSavedSearch = useCallback(async (item: SavedSearch) => {
    setSavedSearches((prev) => prev.filter((s) => s.id !== item.id))
    try {
      await savedSearchAPI.remove(item.id)
    } catch {
      loadSavedSearches()
      toast.error(t('recordingsPage.savedSearchFailed'))
    }
  }, [loadSavedSearches, toast, t])

  /** Сброс всех фильтров к состоянию «весь день, все камеры, без поиска». */
  const resetFilters = useCallback(() => {
    setTimeFrom('')
    setTimeTo('')
    setSearchInput('')
    setSearchQuery('')
    setDetectionFilter('all')
    setRecordKind('all')
    setCameraMode('all')
    setSelected([])
    setPlaying(null)
    setSemanticResults([])
    setSemanticError('')
  }, [])

  /**
   * Открывает запись, в которой лежит найденное событие.
   *
   * Запись уже загружена в дорожки, если попадает в выбранный день и окно
   * времени; если нет — сообщаем об этом, а не открываем пустой плеер.
   */
  const openSemanticMatch = useCallback((match: SemanticMatch) => {
    const item = match.recording_id
      ? allItems.find((candidate) => candidate.id === match.recording_id)
      : undefined
    if (!item) {
      toast.error(t('recordingsPage.matchNotLoaded'))
      return
    }
    const track = tracks.find((tr) => tr.cameraID === item.camera_id)
    setPlaying({ item, color: track?.color || TRACK_COLORS[0] })
  }, [allItems, tracks, toast, t])

  /**
   * Выбор даты из поля ввода.
   *
   * Заодно перелистываем календарь к нужному месяцу: иначе выбранный день
   * оказался бы вне сетки, и левая колонка показывала бы другой месяц,
   * чем тот, за который построена шкала.
   */
  const pickDate = useCallback((value: string) => {
    if (!value) return
    setSelectedDate(value)
    const [pickedYear, pickedMonth] = value.split('-').map(Number)
    if (pickedYear && pickedMonth) {
      setYear(pickedYear)
      setMonth(pickedMonth)
    }
    setPlaying(null)
  }, [])

  /**
   * Защита записи от удаления. Сервер ставит флаг, и очистка по сроку её
   * больше не трогает; шкалу перечитываем, чтобы состояние клипа на ней
   * совпадало с базой.
   */
  const toggleProtectClip = async (item: TimelineItem) => {
    setClipBusy(true)
    try {
      await recordingsAPI.setProtected(item.id, !item.protected)
      toast.success(item.protected
        ? t('recordingsPage.unprotected')
        : t('recordingsPage.protected'))
      // Плеер держит свою копию элемента: без обновления замок на кнопке
      // оставался бы старым до закрытия плеера.
      setPlaying((prev) => (prev && prev.item.id === item.id
        ? { ...prev, item: { ...prev.item, protected: !item.protected } }
        : prev))
      setReloadToken((n) => n + 1)
    } catch {
      toast.error(t('recordingsPage.protectFailed'))
    } finally {
      setClipBusy(false)
    }
  }

  /** Удаление записи. Спрашиваем подтверждение: файл стирается без возврата. */
  const deleteClip = async (item: TimelineItem) => {
    if (!confirm(t('recordingsPage.confirmDelete'))) return
    setClipBusy(true)
    try {
      await recordingsAPI.delete(item.id)
      toast.success(t('recordingsPage.deleted'))
      setPlaying(null)
      setReloadToken((n) => n + 1)
    } catch {
      // Чаще всего 409: запись успели защитить в другой вкладке.
      toast.error(t('recordingsPage.deleteFailed'))
    } finally {
      setClipBusy(false)
    }
  }

  /** Экспорт одного клипа. */
  const exportClip = useCallback((item: TimelineItem) => {
    if (!item.file_path) {
      toast.error(t('recordingsPage.noFile'))
      return
    }
    recordingsAPI.download(
      item.file_path,
      clipFileName(item.camera_name, item.start_time, t('recordingsPage.cameraFallback')),
    )
  }, [toast, t])

  /**
   * Вырезает фрагмент между двумя отмеченными кадрами.
   *
   * Границы приходят в секундах от начала записи с долями: их поставил плеер
   * по времени кадров, а не по целым секундам. Сервер режет ffmpeg с
   * перекодированием, поэтому фрагмент начинается ровно с отмеченного кадра.
   *
   * Имя файла — камера и НАСТЕННЫЕ часы начала и конца фрагмента: по нему
   * потом видно, что внутри, без открытия.
   */
  const saveClipFragment = useCallback(async (
    from: number, to: number,
  ) => {
    const item = playing?.item
    if (!item?.file_path) {
      toast.error(t('recordingsPage.noFile'))
      return
    }
    const pad = (n: number) => String(Math.floor(n)).padStart(2, '0')
    const clock = (offset: number) => {
      const d = new Date(new Date(item.start_time).getTime() + offset * 1000)
      return `${pad(d.getHours())}-${pad(d.getMinutes())}-${pad(d.getSeconds())}`
    }
    const cam = (item.camera_name || t('recordingsPage.cameraFallback'))
      .replace(/[\\/:*?"<>|]/g, '_')
    const name = `${cam}_${clock(from)}_${clock(to)}.mp4`
    try {
      await recordingsAPI.downloadClip(item.file_path, from, to, name)
      toast.success(t('recordingsPage.clipSaved'))
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e)
      toast.error(t('recordingsPage.clipSaveFailed', { error: msg }))
    }
  }, [playing, toast, t])

  // Детекции за время записи: их запрашиваем один раз, а по ходу
  // воспроизведения остаётся показать нужные. Ограничение в 100 событий —
  // защита от длинной записи: важнее не затормозить интерфейс, чем показать
  // сразу все.
  useEffect(() => {
    if (!playing) {
      setArchiveEvents([])
      return
    }
    let cancelled = false
    eventsAPI.list({
      camera_id: playing.item.camera_id,
      from: playing.item.start_time,
      to: playing.item.end_time,
      page_size: 100,
    })
      .then((res) => {
        if (cancelled) return
        // Отбираем события по тому же правилу, что и шкала: иначе в плеере
        // окажутся метки, которых нет в результатах поиска.
        const events = (res.data.events || []).filter((ev) =>
          matchesArchiveQuery(ev, searchQuery, searchInfo?.classes || []))
        setArchiveEvents(events)
      })
      .catch(() => { if (!cancelled) setArchiveEvents([]) })
    return () => { cancelled = true }
  }, [playing, searchQuery, searchInfo])

  /**
   * Записи дорожки с учётом фильтра вида записи.
   *
   * Фильтруем на отрисовке, а не запросом: записи дня уже загружены, их
   * десятки, и переключение между «всеми» и «только постоянными» должно
   * быть мгновенным, без обращения к серверу и мигания шкалы.
   */
  const visibleItems = useCallback(
    (track: Track) =>
      track.items.filter((item) => {
        if (recordKind === 'all') return true
        const isAlways = item.trigger_type === 'always'
        return recordKind === 'always' ? isAlways : !isAlways
      }),
    [recordKind],
  )

  /**
   * Переход к соседней записи той же камеры.
   *
   * Возвращает undefined, если соседей нет: пусть кнопки в плеере не будет,
   * чем кнопка, которая ничего не делает. Порядок — по времени начала, а не
   * по порядку в ответе сервера: шкала у нас временная.
   */
  const adjacentClip = (delta: number) => {
    if (!playing) return undefined
    const track = tracks.find((tr) => tr.cameraID === playing.item.camera_id)
    if (!track) return undefined
    const ordered = [...visibleItems(track)].sort((a, b) => a.start_time.localeCompare(b.start_time))
    const index = ordered.findIndex((item) => item.id === playing.item.id)
    const next = index >= 0 ? ordered[index + delta] : undefined
    if (!next) return undefined
    return () => setPlaying({ item: next, color: track.color })
  }

  /*
   * Смещение внутри записи регистратора.
   *
   * Такую запись браузер перемотать не может: это поток RTSP, а не файл, и
   * перемотка делается новым запросом с другого времени. Поэтому смещение
   * живёт здесь, а ссылка и границы пересчитываются от него.
   */
  const playingIsDvr = Boolean(playing?.item.file_path?.startsWith('dvr:'))
  const seekOffset = playingIsDvr ? (playing?.startAt ?? 0) : 0
  const dvrStart = playing && playingIsDvr
    ? new Date(new Date(playing.item.start_time).getTime() + seekOffset * 1000)
    : null
  const dvrDuration = dvrStart && playing
    ? Math.max(0, (new Date(playing.item.end_time).getTime() - dvrStart.getTime()) / 1000)
    : 0

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('recordingsPage.title')}</h1>
          <p>{t('recordingsPage.subtitle', { count: MAX_TRACKS })}</p>
        </div>
      </div>

      {/*
        Панель поиска по архиву.

        Дата, окно времени, камеры, вид записи, тип детекции и свободный
        запрос стоят рядом и читаются сверху вниз: оператор строит запрос
        как предложение («за сегодня, с 18 до 24, с этой камеры, где была
        машина») и сразу видит результат на шкале под панелью.
      */}
      <div className="card" style={{ marginBottom: 16, padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 10 }}>
        {/* Дата и окно времени внутри суток */}
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
          <Calendar size={16} style={{ color: 'var(--accent)' }} />
          <input
            type="date"
            className="input"
            value={selectedDate}
            max={todayIso()}
            onChange={(e) => pickDate(e.target.value)}
            title={t('recordingsPage.pickDate')}
            style={{ fontSize: 13, padding: '4px 8px', width: 'auto' }}
          />

          <Clock size={16} style={{ color: 'var(--accent)', marginLeft: 6 }} />
          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
            {t('recordingsPage.timeRange')}
          </span>
          <input
            type="time"
            className="input"
            value={timeFrom}
            placeholder="00:00"
            onChange={(e) => setTimeFrom(e.target.value)}
            title={t('recordingsPage.timeFrom')}
            style={{ fontSize: 13, padding: '4px 8px', width: 'auto' }}
          />
          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>—</span>
          <input
            type="time"
            className="input"
            value={timeTo}
            // Пустое поле — «до конца суток»: браузер не принимает 24:00,
            // поэтому конец дня задаётся отсутствием значения.
            placeholder="24:00"
            onChange={(e) => setTimeTo(e.target.value)}
            title={t('recordingsPage.timeTo')}
            style={{ fontSize: 13, padding: '4px 8px', width: 'auto' }}
          />

          {/* Части суток: самый частый запрос в один щелчок */}
          {timePresets.map((preset) => {
            const active = timeFrom === preset.from && timeTo === preset.to
            return (
              <button
                key={preset.key}
                className={`btn ${active ? 'btn-primary' : 'btn-outline'} btn-sm`}
                onClick={() => { setTimeFrom(preset.from); setTimeTo(preset.to) }}
              >
                {t(`recordingsPage.timePreset_${preset.key}`)}
              </button>
            )
          })}

          {windowInvalid && (
            <span style={{ fontSize: 12, color: 'var(--danger, #ff453a)' }}>
              {t('recordingsPage.timeRangeInvalid')}
            </span>
          )}
        </div>

        {/* Камеры: все в одной дорожке или только выбранные */}
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
          <Video size={16} style={{ color: 'var(--accent)' }} />
          <button
            className={`btn ${cameraMode === 'all' ? 'btn-primary' : 'btn-outline'} btn-sm`}
            onClick={() => { setCameraMode('all'); setSelected([]); setPlaying(null) }}
          >
            {t('recordingsPage.cameraModeAll')}
          </button>
          <button
            className={`btn ${cameraMode === 'selected' ? 'btn-primary' : 'btn-outline'} btn-sm`}
            onClick={() => setCameraMode('selected')}
          >
            {t('recordingsPage.cameraModeSelected', { count: selected.length, max: MAX_TRACKS })}
          </button>

          <span style={{ fontSize: 12, color: 'var(--text-secondary)', marginLeft: 6 }}>
            {t('recordingsPage.tracks', { selected: selected.length, max: MAX_TRACKS })}
          </span>

          {cameras.map((c) => {
            const idx = selected.indexOf(c.id)
            const on = idx >= 0
            return (
              <button
                key={c.id}
                onClick={() => toggleCamera(c.id)}
                title={on ? t('recordingsPage.removeFromScreen') : t('recordingsPage.showOnScreen')}
                style={{
                  display: 'flex', alignItems: 'center', gap: 6,
                  padding: '4px 10px', borderRadius: 20, fontSize: 12,
                  cursor: 'pointer',
                  border: on ? `1px solid ${TRACK_COLORS[idx % TRACK_COLORS.length]}` : '1px solid var(--border)',
                  // Выбранная камера окрашена в цвет своей дорожки —
                  // так подпись и её метки на шкале узнаются мгновенно.
                  background: on ? `${TRACK_COLORS[idx % TRACK_COLORS.length]}22` : 'transparent',
                  color: on ? TRACK_COLORS[idx % TRACK_COLORS.length] : 'var(--text-secondary)',
                }}
              >
                {on && (
                  <span style={{
                    width: 16, height: 16, borderRadius: '50%',
                    background: TRACK_COLORS[idx % TRACK_COLORS.length],
                    color: '#000', fontSize: 10, fontWeight: 700,
                    display: 'flex', alignItems: 'center', justifyContent: 'center',
                  }}>
                    {idx + 1}
                  </span>
                )}
                {c.name}
              </button>
            )
          })}
        </div>

        {/* Источник архива: наш или диск регистратора.
            Показываем всегда, когда к регистратору вообще что-то подключено:
            иначе оператор не догадывается, что второй источник существует, —
            он виден только у камеры, заведённой по каналу регистратора. */}
        {recorderLink.size > 0 && (
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <HardDrive size={16} style={{ color: 'var(--accent)' }} />
            <span style={{ fontSize: 13 }}>{t('recordingsPage.archiveSource')}</span>
            <button
              className={`btn ${archiveSource === 'local' ? 'btn-primary' : 'btn-outline'} btn-sm`}
              onClick={() => { setArchiveSource('local'); setPlaying(null) }}
            >
              {t('recordingsPage.archiveSourceLocal')}
            </button>
            <button
              className={`btn ${archiveSource === 'recorder' ? 'btn-primary' : 'btn-outline'} btn-sm`}
              disabled={!recorderSource}
              style={recorderSource ? undefined : { opacity: 0.45, cursor: 'not-allowed' }}
              onClick={() => { setArchiveSource('recorder'); setPlaying(null) }}
              title={recorderSource ? recorderSource.recorder.name : t('recordingsPage.archiveSourceHint')}
            >
              {t('recordingsPage.archiveSourceRecorder')}
            </button>
            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {recorderSource
                ? `${recorderSource.recorder.name} · канал ${recorderSource.channel.number + 1}`
                : t('recordingsPage.archiveSourceHint')}
            </span>
          </div>
        )}

        {/* Вид записи, тип детекции и свободный запрос */}
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
          <div style={{ display: 'flex', gap: 4 }}>
            {([
              { v: 'all', label: t('recordingsPage.kindAll') },
              { v: 'events', label: t('recordingsPage.kindEvents') },
              { v: 'always', label: t('recordingsPage.kindAlways') },
            ] as const).map((k) => (
              <button
                key={k.v}
                className={`btn ${recordKind === k.v ? 'btn-primary' : 'btn-outline'} btn-sm`}
                onClick={() => setRecordKind(k.v)}
              >
                {k.label}
              </button>
            ))}
          </div>

          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
            {t('recordingsPage.detectionFilter')}
          </span>
          {/* Фильтр по типам детекций — кнопками, а не списком: в архиве
              оператор щёлкает по типам постоянно, и каждое переключение
              через раскрывающийся список — лишние два клика. Кнопки
              действуют сразу: пересчёт отметок и подсветка дня идут по
              изменению detectionFilter. */}
          <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap' }}>
            {([
              { v: 'all', label: t('recordingsPage.detectChipAll') },
              { v: 'object', label: t('recordingsPage.detectChipObject') },
              { v: 'face', label: t('recordingsPage.detectChipFace') },
              { v: 'plate', label: t('recordingsPage.detectChipPlate') },
              { v: 'line', label: t('recordingsPage.detectChipLine') },
              { v: 'motion', label: t('recordingsPage.detectChipMotion') },
              { v: 'none', label: t('recordingsPage.detectChipNone') },
            ] as const).map((d) => (
              <button
                key={d.v}
                className={`btn ${detectionFilter === d.v ? 'btn-primary' : 'btn-outline'} btn-sm`}
                onClick={() => setDetectionFilter(d.v)}
                style={{ fontSize: 12 }}
              >
                {d.label}
              </button>
            ))}
          </div>

          <Search size={16} style={{ color: 'var(--accent)', marginLeft: 6 }} />
          {/* Режим поиска. Разные инструменты — разные результаты:
              по словам ищет точные вхождения, по смыслу — похожие кадры. */}
          <select
            className="input"
            value={searchMode}
            onChange={(e) => {
              const mode = e.target.value as 'text' | 'semantic'
              setSearchMode(mode)
              // Результаты другого режима не должны остаться на экране:
              // они отвечают на другой вопрос.
              setSemanticResults([])
              setSemanticError('')
              setSearchQuery('')
            }}
            title={t('recordingsPage.searchModeHint')}
            style={{ fontSize: 12, padding: '3px 8px', width: 'auto' }}
          >
            <option value="text">{t('recordingsPage.searchModeText')}</option>
            <option value="semantic">{t('recordingsPage.searchModeSemantic')}</option>
          </select>
          {/* Период — только для поиска по смыслу: он ищет по всему архиву,
              а не по выбранному дню, и оператор должен видеть, за какой
              срок получен ответ. */}
          {searchMode === 'semantic' && (
            <select
              className="input"
              value={semanticDays}
              onChange={(e) => setSemanticDays(Number(e.target.value))}
              title={t('recordingsPage.searchPeriodHint')}
              style={{ fontSize: 12, padding: '3px 8px', width: 'auto' }}
            >
              <option value={1}>{t('recordingsPage.searchPeriodDay')}</option>
              <option value={7}>{t('recordingsPage.searchPeriodWeek')}</option>
              <option value={30}>{t('recordingsPage.searchPeriodMonth')}</option>
            </select>
          )}
          <input
            className="input"
            value={searchInput}
            placeholder={searchMode === 'semantic'
              ? t('recordingsPage.searchSemanticPlaceholder')
              : t('recordingsPage.searchPlaceholder')}
            onChange={(e) => setSearchInput(e.target.value)}
            // Enter — самый ожидаемый способ запустить поиск; запрос
            // уходит только по нему или по кнопке, а не на каждый символ.
            onKeyDown={(e) => { if (e.key === 'Enter') void runSearch() }}
            style={{ fontSize: 13, padding: '4px 8px', minWidth: 240, flex: '0 1 320px' }}
          />
          <button
            className="btn btn-primary btn-sm"
            onClick={() => void runSearch()}
            disabled={semanticLoading}
          >
            {semanticLoading ? <Loader2 size={12} className="spin" /> : null} {t('recordingsPage.searchGo')}
          </button>

          {searchQuery !== '' && searchMode === 'text' && (
            <button
              className="btn btn-outline btn-sm"
              onClick={() => { setSearchInput(''); setSearchQuery('') }}
            >
              <X size={12} /> {t('recordingsPage.searchClear')}
            </button>
          )}

          {matchedClips.length > 0 && (
            <button
              className="btn btn-outline btn-sm"
              onClick={() => {
                const first = matchedClips[0]
                const track = tracks.find((tr) => tr.cameraID === first.camera_id)
                setPlaying({ item: first, color: track?.color || TRACK_COLORS[0] })
              }}
              title={t('recordingsPage.gotoFirstMatchHint')}
            >
              <Film size={12} /> {t('recordingsPage.gotoFirstMatch')}
            </button>
          )}

          <button className="btn btn-outline btn-sm" onClick={resetFilters} style={{ marginLeft: 'auto' }}>
            <RotateCcw size={12} /> {t('recordingsPage.resetFilters')}
          </button>
        </div>

        {/* Итог отбора: сколько записей и событий попало в выборку */}
        <div style={{ display: 'flex', alignItems: 'center', gap: 10, flexWrap: 'wrap', fontSize: 12, color: 'var(--text-secondary)' }}>
          <Trans
            i18nKey="recordingsPage.forDay"
            values={{ count: allItems.length, duration: fmtDuration(totalDuration) }}
            components={{ 1: <strong style={{ color: 'var(--text-primary)' }} /> }}
          />

          {filtering && (
            <span>
              {t('recordingsPage.foundClips', { count: matchedClips.length })}
              {searchInfo ? ` · ${t('recordingsPage.foundEvents', { count: searchInfo.events })}` : ''}
            </span>
          )}

          {/* Что сервер понял из запроса: иначе «красная машина» молча
              превращается в «машина», и оператор не понимает, почему
              находятся не только красные. */}
          {searchQuery !== '' && searchInfo && searchInfo.classes.length > 0 && (
            <span>
              {t('recordingsPage.searchClasses', { classes: searchInfo.classes.join(', ') })}
            </span>
          )}
          {searchQuery !== '' && searchInfo && searchInfo.ignored.length > 0 && (
            <span style={{ color: 'var(--warning, #ff9f0a)' }}>
              {t('recordingsPage.searchIgnored', { words: searchInfo.ignored.join(', ') })}
            </span>
          )}
        </div>
      </div>

      {/*
        Сохранённые поиски.

        Здесь же, а не на отдельной странице: сохранить нужно именно тот
        отбор, который оператор только что собрал выше, а не набирать его
        заново в другом месте.
      */}
      <div className="card" style={{ marginBottom: 16, padding: '10px 14px' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
          <Bell size={15} style={{ color: 'var(--accent)' }} />
          <span style={{ fontWeight: 600, fontSize: 13 }}>
            {t('recordingsPage.savedSearchTitle')}
          </span>
          <button
            className="btn btn-outline btn-sm"
            onClick={() => void saveCurrentSearch()}
            disabled={savedSaving}
          >
            {savedSaving ? <Loader2 size={12} className="spin" /> : <Save size={12} />}
            {' '}{t('recordingsPage.savedSearchSave')}
          </button>
          {searchMode === 'semantic' && (
            <label
              style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 12 }}
              title={t('recordingsPage.savedSearchMinScoreHint')}
            >
              {t('recordingsPage.savedSearchMinScore')}
              <input
                className="input"
                value={savedMinScore}
                onChange={(e) => {
                  // Оставляем только цифры и точку: поле числовое, и
                  // буквы в нём привели бы к NaN в запросе.
                  const next = e.target.value.replace(/[^0-9.]/g, '')
                  setSavedMinScore(next)
                }}
                style={{ width: 64, fontSize: 12, padding: '2px 6px' }}
              />
            </label>
          )}
          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
            {t('recordingsPage.savedSearchHint')}
          </span>
        </div>

        {savedSearches.length > 0 && (
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 10 }}>
            {savedSearches.map((item) => (
              <span
                key={item.id}
                style={{
                  display: 'flex', alignItems: 'center', gap: 8, fontSize: 12,
                  padding: '3px 10px', borderRadius: 14,
                  border: '1px solid var(--border)', color: 'var(--text-secondary)',
                }}
              >
                <span style={{ color: 'var(--text-primary)', fontWeight: 600 }} title={item.query_text}>
                  {item.name}
                </span>
                {item.semantic && (
                  <span
                    title={t('recordingsPage.savedSearchSemanticHint')}
                    style={{
                      fontSize: 10, padding: '1px 6px', borderRadius: 8,
                      background: 'var(--accent)', color: '#fff',
                    }}
                  >
                    {t('recordingsPage.savedSearchSemantic')}
                  </span>
                )}
                {(item.object_classes.length > 0 || item.colors.length > 0) && (
                  <span style={{ opacity: 0.75 }}>
                    {[...item.object_classes, ...item.colors].join(' · ')}
                  </span>
                )}
                {item.triggered_count > 0 && (
                  <span style={{ opacity: 0.6 }}>
                    {t('recordingsPage.savedSearchTriggered', { count: item.triggered_count })}
                  </span>
                )}
                <label style={{ display: 'flex', alignItems: 'center', gap: 4, cursor: 'pointer' }}>
                  <input
                    type="checkbox"
                    checked={item.notify}
                    onChange={() => void toggleSavedNotify(item)}
                  />
                  {t('recordingsPage.savedSearchNotify')}
                </label>
                <button
                  onClick={() => void removeSavedSearch(item)}
                  title={t('recordingsPage.savedSearchDelete')}
                  style={{
                    background: 'transparent', border: 'none', cursor: 'pointer',
                    color: 'inherit', padding: 0, lineHeight: 1, fontSize: 14,
                  }}
                >
                  ×
                </button>
              </span>
            ))}
          </div>
        )}
      </div>

      {/*
        Результаты поиска по смыслу — отдельной лентой кадров.

        Почему не только отметки на шкале: событие может оказаться вне
        выбранной дорожки, а снимок — единственное, по чему оператор сразу
        поймёт, то это или не то. Название класса и доля сходства стоят
        рядом, чтобы не приходилось верить одному числу.
      */}
      {searchMode === 'semantic' && (semanticResults.length > 0 || semanticError !== '' || semanticDiag) && (
        <div className="card" style={{ marginBottom: 16, padding: '12px 14px' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 10 }}>
            <Film size={15} style={{ color: 'var(--accent)' }} />
            <span style={{ fontWeight: 600 }}>{t('recordingsPage.semanticTitle')}</span>
            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {t('recordingsPage.foundEvents', { count: semanticResults.length })}
            </span>

            {/* Режим виден сразу и отдельно от технической диагностики:
                блок ниже читает тот, кто уже понял, что что-то не так. */}
            {semanticDiag && semanticResults.length > 0 && (() => {
              const mode = semanticMode(semanticDiag)
              const tone = mode === 'words' ? 'var(--warning, #f59e0b)' : 'var(--accent)'
              const label = mode === 'semantic'
                ? t('recordingsPage.semanticModeSemantic')
                : mode === 'mixed'
                  ? t('recordingsPage.semanticModeMixed')
                  : t('recordingsPage.semanticModeWords')
              const reason = mode === 'words' ? semanticWordsReason(semanticDiag) : 'none'
              return (
                <span
                  style={{
                    fontSize: 11, padding: '2px 8px', borderRadius: 999,
                    border: `1px solid ${tone}`, color: tone, fontWeight: 600,
                  }}
                  title={t('recordingsPage.semanticModeHint')}
                >
                  {label}
                  {reason !== 'none' && ` — ${t(`recordingsPage.semanticModeWhy_${reason}`)}`}
                </span>
              )
            })()}
          </div>

          {semanticColorRelaxed && (
            <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 8 }}>
              {t('recordingsPage.semanticColorRelaxed')}
            </div>
          )}

          {semanticVehicleRelaxed && (
            <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 8 }}>
              {t('recordingsPage.semanticVehicleRelaxed')}
            </div>
          )}

          {/* Чем разобрана фраза, теперь видно в блоке диагностики —
              дублировать эту строку незачем. */}
          {semanticParsedBy !== '' && !semanticDiag && (
            <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 8 }}>
              {t('recordingsPage.semanticParsedBy', {
                source: t(`recordingsPage.semanticParsed_${semanticParsedBy}`),
              })}
            </div>
          )}

          {/* Почему нашлось именно это — и почему не нашлось ничего.
              Без объяснения пустая выдача читается как «поиск сломан». */}
          {semanticDiag && (
            <SemanticDiagnostics
              diag={semanticDiag}
              onLowerThreshold={() => {
                // Ниже лучшего сходства на пять сотых: этого хватает, чтобы
                // увидеть похожие кадры, но не превратить выдачу в «всё подряд».
                const next = Math.max(0.05, Math.round((semanticDiag.best_score - 0.05) * 100) / 100)
                setSemanticMinScore(next)
                void runSearch()
              }}
              onResetThreshold={() => {
                setSemanticMinScore(undefined)
                void runSearch()
              }}
              minScore={semanticMinScore}
            />
          )}

          {(semanticParsed.classes.length > 0 || semanticParsed.colors.length > 0
            || semanticParsed.vehicle.length > 0 || semanticDrop.length > 0) && (
            <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', alignItems: 'center', marginBottom: 8 }}>
              {semanticParsed.classes.map((value) => (
                <button
                  key={`class-${value}`}
                  onClick={() => toggleSemanticChip('classes')}
                  title={t('recordingsPage.semanticChipHint')}
                  style={chipStyle}
                >
                  {value} ×
                </button>
              ))}
              {semanticParsed.colors.map((value) => (
                <button
                  key={`color-${value}`}
                  onClick={() => toggleSemanticChip('colors')}
                  title={t('recordingsPage.semanticChipHint')}
                  style={chipStyle}
                >
                  {value} ×
                </button>
              ))}
              {semanticParsed.vehicle.length > 0 && (
                <button
                  onClick={() => toggleSemanticChip('vehicle')}
                  title={t('recordingsPage.semanticChipHint')}
                  style={chipStyle}
                >
                  {semanticParsed.vehicle.join(' ')} ×
                </button>
              )}
              {semanticDrop.length > 0 && (
                <button
                  onClick={() => { setSemanticDrop([]); void runSearch([]) }}
                  style={{ ...chipStyle, background: 'transparent', color: 'var(--accent)' }}
                >
                  {t('recordingsPage.semanticChipReset')}
                </button>
              )}
            </div>
          )}

          {semanticError !== '' && (
            <div style={{ fontSize: 13, color: 'var(--danger, #ff453a)' }}>{semanticError}</div>
          )}

          {semanticResults.length === 0 && semanticError === '' && (
            <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
              {t('recordingsPage.semanticEmpty')}
            </div>
          )}

          <div style={{ display: 'flex', gap: 10, flexWrap: 'wrap' }}>
            {semanticResults.map((match) => (
              // Карточка — не <button>, а div с обработчиком: внутри есть
              // ещё одна кнопка («Похожие»), а вложенные кнопки — неверная
              // разметка и ломают клавиатурную навигацию.
              <div
                key={match.event_id}
                role="button"
                tabIndex={0}
                onClick={() => openSemanticMatch(match)}
                onKeyDown={(e) => { if (e.key === 'Enter' || e.key === ' ') openSemanticMatch(match) }}
                title={`${match.camera_name} · ${fmtTime(match.timestamp)}\n${
                  match.object_class === 'speech'
                    ? t('recordingsPage.semanticFoundByWords')
                    : t('recordingsPage.semanticScore', { score: Math.round(match.score * 100) })
                }`}
                style={{
                  width: 148, padding: 0,
                  border: '1px solid var(--border)', borderRadius: 8,
                  background: 'transparent', cursor: 'pointer',
                  overflow: 'hidden', textAlign: 'left',
                }}
              >
                {/* У речи нет кадра — вместо снимка сам звук: оператор
                    слышит фразу и видит её текст ниже. */}
                {match.object_class === 'speech' ? (
                  <div style={{
                    padding: '6px 8px 0', background: 'rgba(14,165,233,0.12)',
                    height: 84, boxSizing: 'border-box',
                  }}>
                    <div style={{
                      display: 'flex', alignItems: 'center', gap: 4, fontSize: 11,
                      color: MARK_COLORS.speech, fontWeight: 600,
                    }}>
                      <Mic size={12} /> {t('recordingsPage.speechKind')}
                    </div>
                    <audio
                      controls
                      preload="none"
                      src={audioAPI.clipUrl(match.event_id)}
                      onClick={(e) => e.stopPropagation()}
                      style={{ width: '100%', height: 26, marginTop: 4 }}
                    />
                  </div>
                ) : (
                  <img
                    src={archiveAPI.snapshotUrl(match.event_id)}
                    alt=""
                    style={{
                      width: '100%', height: 84, objectFit: 'cover',
                      display: 'block', background: '#000',
                    }}
                  />
                )}
                <div style={{ padding: '6px 8px', fontSize: 11, color: 'var(--text-secondary)', lineHeight: 1.35 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
                    {match.color && (
                      <span
                        title={match.color}
                        style={{
                          width: 8, height: 8, borderRadius: '50%',
                          background: match.color,
                          border: '1px solid rgba(255,255,255,0.4)',
                          flex: '0 0 auto',
                        }}
                      />
                    )}
                    <span style={{ color: 'var(--text-primary)', fontWeight: 600 }}>
                      {fmtTime(match.timestamp)}
                    </span>
                    {match.lexical && (
                      <span title={t('recordingsPage.semanticLexicalHint')} style={{ fontSize: 10 }}>
                        ✓
                      </span>
                    )}
                  </div>
                  <div style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                    {match.camera_name}
                  </div>
                  {/* Имя из справочника: «Катя», владелец номера. По нему
                      оператор и ищет «когда видели», поэтому оно важнее
                      класса объекта. */}
                  {match.matched_name && (
                    <div
                      style={{
                        overflow: 'hidden', textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap', color: 'var(--accent)', fontWeight: 600,
                      }}
                    >
                      {match.matched_name}
                    </div>
                  )}
                  {/* Номер: по нему оператор и понимает, тот ли это кадр.
                      Если совпал не целиком (без региона или с ошибкой
                      чтения), это видно рядом: одна перепутанная OCR буква
                      делает номер чужим, и такую находку нельзя показывать
                      наравне с точной. */}
                  {match.plate_text && (
                    <div
                      style={{
                        marginTop: 2,
                        fontFamily: 'ui-monospace, monospace',
                        fontWeight: 600,
                        letterSpacing: '0.02em',
                      }}
                    >
                      {match.plate_text}
                      {match.plate_match === 'core' && (
                        <span
                          title={t('recordingsPage.plateMatchCoreHint')}
                          style={{
                            marginLeft: 4, fontFamily: 'inherit', fontWeight: 500,
                            fontSize: 10, color: 'var(--text-secondary)',
                          }}
                        >
                          {t('recordingsPage.plateMatchCore')}
                        </span>
                      )}
                      {match.plate_match === 'fuzzy' && (
                        <span
                          title={t('recordingsPage.plateMatchFuzzyHint')}
                          style={{
                            marginLeft: 4, fontFamily: 'inherit', fontWeight: 500,
                            fontSize: 10, color: '#f59e0b',
                          }}
                        >
                          {t('recordingsPage.plateMatchFuzzy')}
                        </span>
                      )}
                    </div>
                  )}
                  {/* Описание машины: по этим признакам и нашёлся кадр на
                      запрос «белая камри». Без него оператор видит только
                      класс и процент сходства и не понимает, почему кадр
                      попал в выдачу. */}
                  {match.vehicle && vehicleAttrsText(vehicleFromApi(match.vehicle)) && (
                    <div
                      title={vehicleAttrsText(vehicleFromApi(match.vehicle))}
                      style={{
                        marginTop: 2,
                        overflow: 'hidden', textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap', color: 'var(--text-primary)',
                      }}
                    >
                      {vehicleAttrsText(vehicleFromApi(match.vehicle))}
                    </div>
                  )}
                  {match.caption && (
                    <div
                      title={match.caption}
                      style={{
                        marginTop: 2,
                        // Две строки описания: в карточку шириной 148 px
                        // больше не влезает, а обрезать по одному слову
                        // бессмысленно.
                        display: '-webkit-box',
                        WebkitLineClamp: 2,
                        WebkitBoxOrient: 'vertical',
                        overflow: 'hidden',
                        fontStyle: 'italic',
                      }}
                    >
                      {match.caption}
                    </div>
                  )}
                  <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 4 }}>
                    <span>
                      {match.object_class === 'speech'
                        ? t('recordingsPage.speechKind')
                        : match.object_class}
                      {/* Ноль сходства — кадр нашёлся по точным признакам,
                          а не по картинке. Так и пишем: число 0% рядом с
                          классом читалось бы как «поиск не уверен», хотя
                          здесь его просто нет. */}
                      {match.score > 0
                        ? ` · ${Math.round(match.score * 100)}%`
                        : match.by_caption
                          ? ` · ${t('recordingsPage.semanticFoundByCaption')}`
                          : ` · ${t('recordingsPage.semanticFoundByWords')}`}
                    </span>
                    <button
                      onClick={(e) => { e.stopPropagation(); void runSimilar(match) }}
                      title={t('recordingsPage.semanticSimilarHint')}
                      style={{
                        fontSize: 10, padding: '1px 5px', borderRadius: 4,
                        border: '1px solid var(--border)', background: 'transparent',
                        color: 'var(--text-secondary)', cursor: 'pointer',
                      }}
                    >
                      {t('recordingsPage.semanticSimilar')}
                    </button>
                  </div>
                </div>
              </div>
            ))}
          </div>
        </div>
      )}

      <div className="grid layout-calendar" style={{ gap: 16 }}>
        {/* Календарь */}
        <div className="card" style={{ padding: 14, alignSelf: 'start' }}>
          <div style={{
            display: 'flex', alignItems: 'center', justifyContent: 'space-between',
            marginBottom: 12,
          }}>
            <button className="btn btn-outline btn-sm" onClick={() => shiftMonth(-1)}>
              <ChevronLeft size={14} />
            </button>
            <span style={{ fontWeight: 600, display: 'flex', alignItems: 'center', gap: 6 }}>
              <Calendar size={15} style={{ color: 'var(--accent)' }} />
              {monthName} {year}
              {loadingCalendar && <Loader2 size={13} className="spin" />}
            </span>
            <button className="btn btn-outline btn-sm" onClick={() => shiftMonth(1)}>
              <ChevronRight size={14} />
            </button>
          </div>

          {/* Заголовки дней недели */}
          <div style={{
            display: 'grid', gridTemplateColumns: 'repeat(7, 1fr)',
            gap: 4, marginBottom: 4,
          }}>
            {weekdayNamesList.map((w) => (
              <div key={w} style={{
                textAlign: 'center', fontSize: 11,
                color: 'var(--text-secondary)', padding: '2px 0',
              }}>
                {w}
              </div>
            ))}
          </div>

          {/* Числа месяца */}
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(7, 1fr)', gap: 4 }}>
            {calendarCells.map((cell, idx) => {
              if (cell.day === 0) {
                return <div key={`e-${idx}`} />
              }

              const isSelected = cell.date === selectedDate
              const isToday = cell.date === todayIso()

              return (
                <button
                  key={cell.date}
                  onClick={() => pickDate(cell.date)}
                  title={cell.info
                    ? t('recordingsPage.dayTooltip', {
                        count: cell.info.count,
                        duration: fmtDuration(cell.info.duration),
                        events: cell.info.events || 0,
                        triggers: cell.info.triggers.map((tr) => triggerLabel(tr)).join(', '),
                      })
                    : t('recordingsPage.noRecords')}
                  style={{
                    aspectRatio: '1',
                    borderRadius: 6,
                    cursor: 'pointer',
                    fontSize: 13,
                    display: 'flex',
                    flexDirection: 'column',
                    alignItems: 'center',
                    justifyContent: 'center',
                    gap: 2,
                    border: isSelected
                      ? '2px solid var(--accent)'
                      : (isToday ? '1px solid var(--border)' : '1px solid transparent'),
                    // Дни с записями подсвечены: по ним оператор и ищет.
                    background: cell.hasRecords
                      ? (isSelected ? 'rgba(47,129,247,0.25)' : 'rgba(47,129,247,0.10)')
                      : 'transparent',
                    // Пустой день приглушён, чтобы не отвлекать внимание.
                    color: cell.hasRecords ? 'var(--text-primary)' : 'var(--text-secondary)',
                    fontWeight: cell.hasRecords ? 600 : 400,
                  }}
                >
                  {cell.day}
                  {/* Счётчик в ячейке: сколько записей и было ли событие.
                      Без числа оператор видит только «день не пустой» и всё
                      равно открывает его, чтобы понять объём. */}
                  {cell.hasRecords && (
                    <span style={{
                      display: 'flex', alignItems: 'center', gap: 3,
                      fontSize: 9, lineHeight: 1, fontWeight: 500,
                      color: 'var(--text-secondary)',
                    }}>
                      {cell.info && cell.info.count > 0 ? cell.info.count : ''}
                      {(cell.info?.events || 0) > 0 && (
                        <span style={{
                          width: 4, height: 4, borderRadius: '50%',
                          background: 'var(--success)',
                        }} />
                      )}
                    </span>
                  )}
                </button>
              )
            })}
          </div>

          {/* Сводка по выбранному дню */}
          {selectedDayInfo && (
            <div style={{
              marginTop: 12, paddingTop: 10, borderTop: '1px solid var(--border)',
              fontSize: 12, color: 'var(--text-secondary)',
            }}>
              <div style={{ marginBottom: 4 }}>
                <Clock size={12} style={{ verticalAlign: -2 }} /> {selectedDate}
              </div>
              <div>{t('recordingsPage.entries', { count: selectedDayInfo.count })}, {fmtDuration(selectedDayInfo.duration)}</div>
              {(selectedDayInfo.events || 0) > 0 && (
                <div>{t('recordingsPage.dayEvents', { count: selectedDayInfo.events })}</div>
              )}
              <div style={{ marginTop: 4, display: 'flex', gap: 10, flexWrap: 'wrap' }}>
                {selectedDayInfo.triggers.map((tr) => (
                  <span key={tr} style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
                    <span style={{
                      width: 8, height: 8, borderRadius: 2,
                      background: TRIGGER_COLORS[tr] || '#8b98a5',
                    }} />
                    {triggerLabel(tr)}
                  </span>
                ))}
              </div>
            </div>
          )}
        </div>

        {/* Дорожки и плеер */}
        <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
          {/* Плеер: показывается при выборе записи.

              Свой компонент, а не <video controls>: на шкале плеера видны
              отметки детекций внутри записи. У непрерывной записи это
              единственный способ найти нужный момент — она длинная, и без
              отметок оператор перематывает наугад. */}
          {playing && (
            <div className="card" ref={playerRef} style={{ padding: 10 }}>
              <ArchivePlayer
                // Смещение в ключе: перемотка записи регистратора — это
                // новый поток с другого места, значит и плеер новый.
                key={`${playing.item.id}:${seekOffset}`}
                src={
                  // Запись из архива регистратора играет тот же плеер, но
                  // поток отдаёт сам регистратор: ссылка ведёт на наш
                  // обработчик, который читает архив устройства.
                  playingIsDvr && recorderSource && dvrStart
                    ? recordersAPI.streamUrl(
                        recorderSource.recorder.id,
                        recorderSource.channel.number,
                        dvrStart.toISOString(),
                        playing.item.end_time,
                      )
                    : recordingsAPI.fileUrl(playing.item.file_path || '')
                }
                startTime={dvrStart ? dvrStart.toISOString() : playing.item.start_time}
                durationSec={dvrStart ? dvrDuration : Math.max(
                  0,
                  (new Date(playing.item.end_time).getTime() -
                    new Date(playing.item.start_time).getTime()) / 1000,
                )}
                events={archiveEvents}
                title={`${playing.item.camera_name} · ${fmtTime(playing.item.start_time)} — ${fmtTime(playing.item.end_time)}${
                  playing.item.trigger_type ? ` · ${triggerLabel(playing.item.trigger_type)}` : ''
                }${
                  // Полный список причин: клип мог быть собран сразу из-за
                  // человека, его лица и номера машины.
                  playing.item.triggers?.length
                    ? ` · ${playing.item.triggers
                        .map((tr) => (tr.detail ? `${triggerLabel(tr.type)}: ${tr.detail}` : triggerLabel(tr.type)))
                        .join(', ')}`
                    : ''
                }`}
                color={playing.color}
                // Имя для сохранённого кадра: камера, а время кадра
                // подставит сам плеер — он знает секунду, а страница нет.
                fileNameBase={playing.item.camera_name
                  || t('recordingsPage.cameraFallback')}
                detectionFilter={detectionFilter}
                // Поток регистратора стартует уже с нужного места, поэтому
                // начальную секунду передаём только файлу.
                startAtSec={dvrStart ? 0 : (playing.startAt ?? 0)}
                onSeekRequest={
                  playingIsDvr
                    ? (sec) => setPlaying((prev) => (
                        prev && prev.item.id === playing.item.id
                          ? { ...prev, startAt: (prev.startAt ?? 0) + sec }
                          : prev
                      ))
                    : undefined
                }
                onClose={() => setPlaying(null)}
                onPrev={adjacentClip(-1)}
                onNext={adjacentClip(1)}
                // У записи регистратора нет нашего файла: её нельзя
                // скачать, защитить, удалить или вырезать из неё фрагмент —
                // кнопки просто не показываем.
                onDownload={
                  playing.item.file_path?.startsWith('dvr:')
                    ? undefined
                    : () => exportClip(playing.item)
                }
                onSaveClip={
                  playing.item.file_path?.startsWith('dvr:')
                    ? undefined
                    : saveClipFragment
                }
                onToggleProtect={
                  playing.item.file_path?.startsWith('dvr:')
                    ? undefined
                    : () => void toggleProtectClip(playing.item)
                }
                onDelete={
                  playing.item.file_path?.startsWith('dvr:')
                    ? undefined
                    : () => void deleteClip(playing.item)
                }
                protected={Boolean(playing.item.protected)}
                busy={clipBusy}
              />
            </div>
          )}

          {/* Шкала дня: по одной дорожке на камеру */}
          <div className="card" style={{ padding: 14 }}>
            <div style={{
              display: 'flex', alignItems: 'center', gap: 12, marginBottom: 10,
              flexWrap: 'wrap',
            }}>
              <span style={{ fontWeight: 600 }}>{t('recordingsPage.timeline')}</span>
              <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {selectedDate}
                {activeWindowLabel && ` · ${activeWindowLabel}`}
              </span>
              <div style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 8 }}>
                {tracks.some((t) => t.loading) && <Loader2 size={14} className="spin" />}
                <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('recordingsPage.scale')}</span>
                <button className="btn btn-outline btn-sm" onClick={() => setZoom((z) => Math.max(ZOOM_MIN, z / 1.5))}>−</button>
                <span style={{ fontSize: 12, minWidth: 40, textAlign: 'center' }}>
                  {zoom.toFixed(1)}×
                </span>
                <button className="btn btn-outline btn-sm" onClick={() => setZoom((z) => Math.min(ZOOM_MAX, z * 1.5))}>+</button>
              </div>
            </div>

            {/*
              Прокручиваемая шкала: ширина внутреннего слоя растёт с
              масштабом, поэтому при увеличении появляется прокрутка и
              можно дойти до нужной минуты.
            */}
            <div
              ref={timelineRef}
              onWheel={onWheel}
              style={{ overflowX: 'auto', overflowY: 'hidden' }}
            >
              <div style={{ width: timelineWidth, minWidth: TIMELINE_MIN_WIDTH, position: 'relative' }}>
                {/* Подписи часов */}
                <div style={{
                  position: 'relative', height: 22,
                  borderBottom: '1px solid var(--border)',
                }}>
                  {hourMarks.map((h) => (
                    <div key={h} style={{
                      position: 'absolute',
                      left: `${(h / 24) * 100}%`,
                      fontSize: 11, color: 'var(--text-secondary)',
                      transform: 'translateX(-50%)',
                    }}>
                      {String(h).padStart(2, '0')}:00
                    </div>
                  ))}
                </div>

                {/* Дорожки камер */}
                <div style={{ position: 'relative' }}>
                {tracks.map((track, tIdx) => (
                  <div
                    key={track.cameraID || `all-${tIdx}`}
                    style={{
                      position: 'relative',
                      height: TRACK_HEIGHT,
                      borderBottom: '1px solid var(--border)',
                    }}
                  >
                    {/* Линии часов: помогают глазу вести отсчёт по шкале */}
                    {hourMarks.map((h) => (
                      <div key={`l-${h}`} style={{
                        position: 'absolute', top: 0, bottom: 0,
                        left: `${(h / 24) * 100}%`,
                        borderLeft: '1px solid var(--border)', opacity: 0.35,
                      }} />
                    ))}

                    {/* Подпись дорожки поверх шкалы: имя камеры видно,
                        не уводя взгляд в панель выбора. */}
                    <div style={{
                      position: 'sticky', left: 4, top: 2, height: 0,
                      fontSize: 10, color: track.color, zIndex: 3,
                      pointerEvents: 'none', whiteSpace: 'nowrap',
                    }}>
                      {tracks.length > 1 ? `${tIdx + 1}. ${track.cameraName}` : ''}
                    </div>

                    {/* Подсветка детекций: тонкие полоски внизу дорожки
                        показывают, где в течение суток были события.
                        Рисуются ПОД клипами, чтобы не перекрывать их. */}
                    {detectionMarks
                      .filter((m) => !track.cameraID || m.camera_id === track.cameraID)
                      .map((m, i) => (
                        <div
                          key={`mark-${i}`}
                          title={t('recordingsPage.detectionMark', {
                            count: m.count,
                            type: t(`recordingsPage.mark${
                              m.kind.charAt(0).toUpperCase() + m.kind.slice(1)
                            }`),
                          })}
                          style={{
                            position: 'absolute',
                            left: `${m.start_ratio * 100}%`,
                            width: `${Math.max(0.08, (m.end_ratio - m.start_ratio) * 100)}%`,
                            bottom: 1, height: 3, borderRadius: 1,
                            background: MARK_COLORS[m.kind] || '#8b98a5',
                            opacity: 0.85,
                          }}
                        />
                      ))}

                    {visibleItems(track).map((item) => {
                      const left = `${item.start_ratio * 100}%`
                      // Минимальная ширина: клип в 25 секунд при масштабе 1
                      // занимает доли процента и был бы невидим.
                      const width = `${Math.max(0.15, (item.end_ratio - item.start_ratio) * 100)}%`
                      const isPlaying = playing?.item.id === item.id
                      // Совпадение с поиском: такие клипы подсвечиваем, а
                      // остальные приглушаем — на сутках из сотни полос
                      // иначе не найти нужную. Совпадением считаем и
                      // найденное по смыслу: оба режима должны подсвечивать
                      // результат одинаково.
                      const matchInfo = matchByRecording.get(item.id)
                      const matched = Boolean(matchInfo) || semanticClipIds.has(item.id)
                      const dimmed = filtering && !matched

                      return (
                        <button
                          key={item.id}
                          onClick={() => {
                            // Запись с регистратора, который не отдаёт
                            // архив потоком: плеер тут бессилен.
                            if (item.file_path?.startsWith('dvr:') && !recorderPlayback) {
                              toast.info(t('recordingsPage.recorderNoPlayback'))
                              return
                            }
                            setPlaying({ item, color: track.color })
                          }}
                          onDoubleClick={() => exportClip(item)}
                          title={`${item.camera_name}\n${fmtTime(item.start_time)} — ${fmtTime(item.end_time)}${item.trigger_type ? `\n${triggerLabel(item.trigger_type)}` : ''}${
                            matchInfo
                              ? `\n${t('recordingsPage.matchTooltip', {
                                  count: matchInfo.count,
                                  classes: matchInfo.object_classes.join(', ') || '—',
                                })}`
                              : ''
                          }\n\n${t('recordingsPage.clipTooltip')}`}
                          style={{
                            position: 'absolute',
                            left, width,
                            top: 6,
                            height: 20,
                            // Цвет метки — причина записи, но дорожка с одной
                            // камерой остаётся узнаваемой по подписи.
                            background: tracks.length > 1
                              ? track.color
                              : (TRIGGER_COLORS[item.trigger_type] || '#8b98a5'),
                            border: isPlaying ? '2px solid #fff' : 'none',
                            borderRadius: 3,
                            cursor: 'pointer',
                            padding: 0,
                            opacity: dimmed ? 0.2 : (playing && !isPlaying ? 0.5 : 1),
                            // Совпадение обведено, чтобы его было видно и
                            // при сильном уменьшении шкалы.
                            boxShadow: matched ? '0 0 0 2px #fff, 0 0 8px #fff' : undefined,
                            zIndex: matched ? 2 : 1,
                            // Отметки внутри клипа не должны вылезать за его
                            // границы: у коротких записей ширина — доли
                            // процента.
                            overflow: 'hidden',
                          }}
                        >
                          {/* Отметки детекций внутри самой записи. Для
                              непрерывной записи это единственный способ
                              увидеть, что в ней было событие, не открывая
                              плеер: клип длиной в пять минут на шкале суток
                              всё равно выглядит одинаково.

                              Ограничение в 40 отметок на клип: больше не
                              поместится в 20 пикселей высоты, а тысяч
                              элементов браузер не отрисует. */}
                          {detectionFilter !== 'none' &&
                            detectionMarks
                              .filter(
                                (m) =>
                                  m.camera_id === item.camera_id &&
                                  m.end_ratio >= item.start_ratio &&
                                  m.start_ratio <= item.end_ratio &&
                                  (detectionFilter === 'all' || m.kind === detectionFilter),
                              )
                              .slice(0, 40)
                              .map((m, mi) => {
                                const span = item.end_ratio - item.start_ratio
                                if (span <= 0) return null
                                const offset = Math.max(
                                  0,
                                  Math.min(span, Math.max(m.start_ratio, item.start_ratio) - item.start_ratio),
                                )
                                return (
                                  <span
                                    key={mi}
                                    style={{
                                      position: 'absolute',
                                      left: `${(offset / span) * 100}%`,
                                      bottom: 1,
                                      width: 2,
                                      height: 7,
                                      borderRadius: 1,
                                      background: MARK_COLORS[m.kind] || '#fff',
                                      opacity: 0.95,
                                      pointerEvents: 'none',
                                    }}
                                  />
                                )
                              })}
                        </button>
                      )
                    })}

                    {visibleItems(track).length === 0 && !track.loading && (
                      <div style={{
                        position: 'absolute', inset: 0,
                        display: 'flex', alignItems: 'center', justifyContent: 'center',
                        color: 'var(--text-secondary)', fontSize: 12,
                      }}>
                        {t('recordingsPage.noRecordsThatDay')}
                      </div>
                    )}
                  </div>
                ))}

                {/* Затемнение времени, которое оператор исключил окном.
                    Сутки на шкале остаются целыми — так видно, где
                    находится выбранный участок относительно дня. */}
                {(timeWindow.from > 0.0001 || timeWindow.to < 0.9999) && (
                  <>
                    <div style={{
                      position: 'absolute', top: 0, bottom: 0, left: 0,
                      width: `${timeWindow.from * 100}%`,
                      background: 'rgba(0,0,0,0.45)', pointerEvents: 'none',
                    }} />
                    <div style={{
                      position: 'absolute', top: 0, bottom: 0,
                      left: `${timeWindow.to * 100}%`, right: 0,
                      background: 'rgba(0,0,0,0.45)', pointerEvents: 'none',
                    }} />
                  </>
                )}
                </div>

                {/* Легенда */}
                <div style={{
                  marginTop: 10, display: 'flex', gap: 14,
                  fontSize: 12, color: 'var(--text-secondary)', flexWrap: 'wrap',
                }}>
                  {tracks.length <= 1 && Object.keys(TRIGGER_KEYS).map((key) => (
                    <span key={key} style={{ display: 'flex', alignItems: 'center', gap: 5 }}>
                      <span style={{
                        width: 10, height: 10, borderRadius: 2,
                        background: TRIGGER_COLORS[key],
                      }} />
                      {triggerLabel(key)}
                    </span>
                  ))}
                  <span style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 4 }}>
                    <Play size={11} /> {t('recordingsPage.legendHint')}
                  </span>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
    </div>
  )
}
