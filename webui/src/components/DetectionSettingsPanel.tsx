import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  Save, Loader2, Video, AlertCircle, Crosshair,
  CheckCircle2, Trash2, SlidersHorizontal, ScanFace, ArrowLeftRight,
} from 'lucide-react'
import {
  detectionAPI, OBJECT_CLASSES, DETECT_TYPES, PLATE_PATTERNS, detectPatternKey,
  type DetectionSettings, type DetectType, type Point, type RecordMode,
  type PlateSource, type DetectSource,
} from '../api/client'
import { useToast } from '../context/ToastContext'

/**
 * Ключи переводов для списков из api/client.ts.
 *
 * Подписи типов детекции, классов объектов и шаблонов номеров лежат рядом
 * с кодами запросов — там, где о языке интерфейса ничего не знают. Значения
 * (object, person, ru) — часть протокола и не переводятся, поэтому переводим
 * по ним, а не по тексту подписи.
 */
const DETECT_TYPE_KEYS: Record<string, { label: string; hint: string }> = {
  object: { label: 'detectionPanel.detectObject', hint: 'detectionPanel.detectObjectHint' },
  line: { label: 'detectionPanel.detectLine', hint: 'detectionPanel.detectLineHint' },
  face: { label: 'detectionPanel.detectFace', hint: 'detectionPanel.detectFaceHint' },
  plate: { label: 'detectionPanel.detectPlate', hint: 'detectionPanel.detectPlateHint' },
}

const CLASS_KEYS: Record<string, string> = {
  person: 'detectionPanel.classPerson',
  bicycle: 'detectionPanel.classBicycle',
  car: 'detectionPanel.classCar',
  motorcycle: 'detectionPanel.classMotorcycle',
  bus: 'detectionPanel.classBus',
  truck: 'detectionPanel.classTruck',
  dog: 'detectionPanel.classDog',
  cat: 'detectionPanel.classCat',
  backpack: 'detectionPanel.classBackpack',
  suitcase: 'detectionPanel.classSuitcase',
  handbag: 'detectionPanel.classHandbag',
  laptop: 'detectionPanel.classLaptop',
  bottle: 'detectionPanel.classBottle',
  book: 'detectionPanel.classBook',
}

/**
 * Какие классы можно «забыть».
 *
 * Не все классы камеры: человек или машина в кадре — это не забытый предмет.
 * Список — только предметы, которые человек носит и может оставить.
 */
const ABANDONED_CLASSES = ['backpack', 'suitcase', 'handbag', 'laptop', 'bottle', 'book']

const PATTERN_KEYS: Record<string, string> = {
  ru: 'detectionPanel.patternRu',
  by: 'detectionPanel.patternBy',
  kz: 'detectionPanel.patternKz',
  any: 'detectionPanel.patternAny',
}

interface Props {
  cameraId: string
  /** URL снапшота для отрисовки линии (обычно /api/v1/cameras/{id}/snapshot?jwt=...) */
  snapshotUrl?: string
  /**
   * Кадр потока детекции — для линии, зоны объектов и чёрных зон.
   *
   * Зона применяется к тому потоку, который разбирает детектор (main/sub/auto),
   * а обычный снимок камеры — всегда основной поток. Пропорции и поля у них
   * разные (проверено на камере «на гараже»), и зона, нарисованная по одному
   * кадру, смещается относительно другого.
   */
  zoneSnapshotUrl?: string
  /**
   * Кадр потока номеров — для зоны номеров.
   *
   * Отдельный поток: публикатор кадров вырезает зону номеров из того, что
   * задано переменной PLATE_SOURCE_STREAM (по умолчанию — основной поток), и
   * это не обязательно то же, что поток детекции.
   */
  plateSnapshotUrl?: string
}

/** Разворачивает настройки с сервера в локальное состояние формы. */
function toForm(s: DetectionSettings) {
  return {
    enabled: s.enabled,
    object_classes: s.object_classes || [],
    min_confidence: s.min_confidence ?? 0.4,
    detect_types: (s.detect_types || ['object']) as DetectType[],
    zone: s.zone || [],
    // Чёрные зоны: массив полигонов.
    ignore_zones: (s.ignore_zones || []) as Point[][],
    line: s.line || [],
    line_direction: s.line_direction || 'both',
    save_snapshots: s.save_snapshots ?? true,
    record_mode: (s.record_mode || 'off') as RecordMode,
    prebuffer_sec: s.prebuffer_sec ?? 10,
    postbuffer_sec: s.postbuffer_sec ?? 20,
    cooldown_sec: s.cooldown_sec ?? 30,
    // Настройки распознавания номеров
    plate_zone: s.plate_zone || [],
    plate_min_length: s.plate_min_length ?? 8,
    plate_max_length: s.plate_max_length ?? 12,
    plate_pattern: s.plate_pattern || '',
    plate_min_confidence: s.plate_min_confidence ?? 0.3,
    // Кто читает номер: наш сервер, камера с NPU или оба.
    plate_source: (s.plate_source || 'server') as PlateSource,
    detect_source: (s.detect_source || 'auto') as DetectSource,
    // Считать ли атрибуты машины (модель mm2) для номеров этой камеры.
    // По умолчанию выключено: это процессорное время на каждом кадре с
    // номером, и включать его всему парку незачем.
    vehicle_attributes: s.vehicle_attributes ?? false,
    // Фильтры точности: отсекают ложные срабатывания.
    min_object_area: s.min_object_area ?? 0.004,
    max_object_area: s.max_object_area ?? 0.9,
    max_aspect_ratio: s.max_aspect_ratio ?? 5.0,
    static_seconds: s.static_seconds ?? 0,
    // Забытые предметы: 0 — режим выключен.
    abandoned_seconds: s.abandoned_seconds ?? 0,
    abandoned_classes: s.abandoned_classes ?? [],
    face_min_confidence: s.face_min_confidence ?? 0.5,
    face_requires_person: s.face_requires_person ?? true,
    // Пороги по классам: пусто — все классы считаются по общему порогу.
    class_thresholds: (s.class_thresholds || {}) as Record<string, number>,
    // Оценка скорости машин по двум рубежам. Пустые линии и нулевая
    // дистанция — калибровки нет, скорость не считается.
    speed: {
      enabled: s.speed?.enabled ?? false,
      line_a: s.speed?.line_a || [],
      line_b: s.speed?.line_b || [],
      distance_m: s.speed?.distance_m ?? 0,
      min_kmh: s.speed?.min_kmh ?? 5,
      max_kmh: s.speed?.max_kmh ?? 250,
    },
  }
}

export default function DetectionSettingsPanel({ cameraId, snapshotUrl, zoneSnapshotUrl, plateSnapshotUrl }: Props) {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [form, setForm] = useState<ReturnType<typeof toForm> | null>(null)
  const [dirty, setDirty] = useState(false)
  // loadError отдельно от toast: при неудаче надо показать это НА МЕСТЕ
  // панели, а не одно всплывающее сообщение, которое уйдёт через пару
  // секунд и оставит после себя пустоту без объяснения.
  const [loadError, setLoadError] = useState<string | null>(null)
  // Счётчик повторов: меняется по кнопке «Повторить» и перезапускает
  // загрузку. Отдельное число, а не функция, потому что эффект должен
  // зависеть от значения — функция снова зациклила бы его.
  const [retryToken, setRetryToken] = useState(0)
  // Какая точка линии ставится следующей: 0 — первая, 1 — вторая
  const [nextPoint, setNextPoint] = useState<0 | 1>(0)
  // Ссылки на кадры РАЗДЕЛЬНЫЕ, и это принципиально.
  //
  // На панели два кадра: один для линии, второй для зоны поиска номеров.
  // Раньше оба использовали одну ссылку, а React оставляет в такой ссылке
  // последний смонтированный элемент — то есть кадр зоны, который ниже по
  // странице. Клик по кадру линии измерялся по нему, координата по вертикали
  // выходила отрицательной, и проверка границ молча выбрасывала клик. Линию
  // нельзя было нарисовать вообще ни на одной камере, где включены номера:
  // внешне это выглядело как «точки не ставятся», без единой ошибки.
  const lineImgRef = useRef<HTMLImageElement>(null)
  // Пропорции кадра для стрелки направления.
  //
  // Без них нормаль линии приходится считать в долях кадра, а кадр не
  // квадратный: стрелка выглядела наклонной и не указывала перпендикуляр.
  // Отношение берём у самой картинки, а не из настроек: превью может быть
  // субпотоком с другими пропорциями, чем основной поток камеры.
  const [lineAspect, setLineAspect] = useState(16 / 9)
  const zoneImgRef = useRef<HTMLImageElement>(null)
  // Кадр для разметки чёрных зон. Отдельный ref: картинка своя, потому что
  // разметка идёт по основному потоку (как и у зоны номеров).
  const ignoreImgRef = useRef<HTMLImageElement>(null)
  // Кадр для рубежей скорости. Отдельная ссылка по той же причине, что и
  // у остальных кадров: React оставляет в одной ссылке последний
  // смонтированный элемент, и клик по чужому кадру даёт координаты не оттуда.
  const speedImgRef = useRef<HTMLImageElement>(null)
  // Индекс зоны, в которую добавляются точки. null — следующая точка
  // начнёт новую зону.
  const [activeIgnoreZone, setActiveIgnoreZone] = useState<number | null>(null)
  // Счётчик пересечений линии за сутки. Нужен, чтобы работу линии было видно
  // сразу: без него пересечение отличается от обычной детекции только
  // содержимым метаданных события.
  const [crossings, setCrossings] = useState<
    { hours: number; forward: number; backward: number; total: number } | null
  >(null)

  useEffect(() => {
    let cancelled = false
    // Сбрасываем прежнее состояние при смене камеры: без этого на новой
    // камере сначала мелькали бы настройки предыдущей.
    setLoading(true)
    setLoadError(null)
    setForm(null)
    detectionAPI.get(cameraId)
      .then((res) => {
        if (cancelled) return
        setForm(toForm(res.data))
        setDirty(false)
        setNextPoint(res.data.line?.length === 1 ? 1 : 0)
      })
      .catch((e) => {
        if (!cancelled) {
          const msg = e.response?.data?.error || t('detectionPanel.loadFailed')
          setLoadError(msg)
          error(msg)
        }
      })
      .finally(() => { if (!cancelled) setLoading(false) })
    loadCrossings()
    return () => { cancelled = true }
    // error НЕ ставим в зависимости намеренно. Функция из useToast
    // создаётся заново при каждом рендере, поэтому зависимость от неё
    // зацикливала эффект: запрос → setState → рендер → новый error →
    // снова запрос. Панель бесконечно показывала «Загрузка» и сыпала
    // запросами, а раздел детекции выглядел пропавшим из карточки.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cameraId, retryToken])

  /**
   * Обновляет счётчик пересечений линии.
   *
   * Объявлена ДО раннего возврата ниже и именно поэтому: ранний возврат
   * пропускает остаток тела компонента, а этот счётчик вызывает эффект,
   * который выполняется сразу после первого рендера. Когда объявление
   * стояло ниже возврата, переменная оставалась неинициализированной, и
   * открытие вкладки «Детекция» падало с «Cannot access ... before
   * initialization» — панель не отрисовывалась вообще.
   *
   * Ошибку здесь не показываем: счётчик — подсказка, и его отсутствие не
   * должно выглядеть как ошибка настроек. Не удалось — счётчика просто
   * нет, панель работает дальше.
   */
  const loadCrossings = () => {
    detectionAPI.crossings(cameraId)
      .then((res) => setCrossings(res.data))
      .catch(() => setCrossings(null))
  }

  if (loading) {
    return (
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, padding: 20, color: 'var(--text-secondary)' }}>
        <Loader2 size={16} className="spin" />
        {t('detectionPanel.loading')}
      </div>
    )
  }
  // Ошибку показываем вместо формы, с понятным текстом и кнопкой повтора.
  // Раньше здесь оставалась вечная «Загрузка», и отличить сбой от
  // медленной сети было невозможно.
  if (loadError || !form) {
    return (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 10, padding: 20 }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, color: 'var(--danger)' }}>
          <AlertCircle size={16} />
          {loadError || t('detectionPanel.unavailable')}
        </div>
        <button
          className="btn btn-outline btn-sm"
          style={{ alignSelf: 'flex-start' }}
          onClick={() => setRetryToken((n) => n + 1)}
        >
          {t('detectionPanel.retry')}
        </button>
      </div>
    )
  }

  /** Обновляет поле формы и помечает её как изменённую. */
  const patch = <K extends keyof typeof form>(key: K, value: (typeof form)[K]) => {
    setForm((f) => (f ? { ...f, [key]: value } : f))
    setDirty(true)
  }

  /**
   * Смена источника чтения номеров.
   *
   * Держим detect_types в согласии: тип "plate" означает «наш сервер ищет
   * и читает номера». Если выбрана камера, серверный OCR надо выключить —
   * иначе на один номер придут два события. Сервер делает то же самое,
   * но интерфейс не должен показывать несогласованное состояние до
   * сохранения.
   */
  const setPlateSource = (value: PlateSource) => {
    if (!form) return
    const wantServer = value === 'server' || value === 'both'
    const types = form.detect_types.filter((x) => x !== 'plate')
    patch('plate_source', value)
    patch('detect_types', (wantServer ? [...types, 'plate'] : types) as DetectType[])
  }

  const toggleArrayItem = <T,>(arr: T[], item: T): T[] =>
    arr.includes(item) ? arr.filter((x) => x !== item) : [...arr, item]

  /**
   * Клик по кадру → точка в нормализованных координатах (0..1).
   *
   * Ссылка на элемент передаётся аргументом, а не берётся из общего поля:
   * так видно, что каждый кадр считается по СВОЕМУ элементу (см. выше про
   * подменённую ссылку).
   */
  const pointFromClick = (
    e: React.MouseEvent<HTMLDivElement>,
    img: HTMLImageElement | null,
  ): Point | null => {
    if (!img) return null
    const rect = img.getBoundingClientRect()
    const x = (e.clientX - rect.left) / rect.width
    const y = (e.clientY - rect.top) / rect.height
    if (x < 0 || x > 1 || y < 0 || y > 1) return null
    return { x, y }
  }

  /** Клик по кадру — ставит точку линии в нормализованных координатах. */
  const handleImageClick = (e: React.MouseEvent<HTMLDivElement>) => {
    const p = pointFromClick(e, lineImgRef.current)
    if (!p) return

    const pts = [...form.line]
    if (nextPoint === 0 || pts.length === 0) {
      pts[0] = p
      pts.length = 1
      setNextPoint(1)
    } else {
      pts[1] = p
      pts.length = 2
      setNextPoint(0)
    }
    patch('line', pts)
  }

  const clearLine = () => {
    patch('line', [])
    setNextPoint(0)
  }

  /**
   * Клик по кадру в разметке рубежей скорости: четыре клика — две
   * точки рубежа A и две точки рубежа B.
   *
   * Порядок именно такой: сначала оба конца ближнего рубежа, потом оба
   * конца дальнего. Так оператор рисует так, как видит: линия поперёк
   * дороги, затем вторая дальше. По этому же порядку считается
   * направление «вперёд» (A → B).
   */
  const handleSpeedClick = (e: React.MouseEvent<HTMLDivElement>) => {
    const p = pointFromClick(e, speedImgRef.current)
    if (!p) return
    const sp = form.speed
    let line_a = [...sp.line_a]
    let line_b = [...sp.line_b]
    if (line_a.length < 2) {
      line_a = line_a.length === 0 ? [p] : [line_a[0], p]
    } else if (line_b.length < 2) {
      line_b = line_b.length === 0 ? [p] : [line_b[0], p]
    } else {
      // Оба рубежа уже есть — начинаем разметку заново с рубежа A.
      line_a = [p]
      line_b = []
    }
    patch('speed', { ...sp, line_a, line_b })
  }

  const clearSpeedLines = () => {
    patch('speed', { ...form.speed, line_a: [], line_b: [] })
  }

  /**
   * Клик по кадру в режиме разметки зоны номеров — добавляет вершину полигона.
   * Зона задаётся прямоугольником по двум кликам: так проще и быстрее, чем
   * обводить номер по контуру, а для поиска номера прямоугольника достаточно.
   */
  const handleZoneClick = (e: React.MouseEvent<HTMLDivElement>) => {
    const p = pointFromClick(e, zoneImgRef.current)
    if (!p) return
    const { x, y } = p

    const pts = [...form.plate_zone]
    if (pts.length === 0 || pts.length >= 2) {
      // Начинаем новый прямоугольник: первая вершина
      patch('plate_zone', [{ x, y }])
    } else {
      // Вторая вершина — достраиваем прямоугольник из двух точек
      const a = pts[0]
      patch('plate_zone', [
        { x: a.x, y: a.y },
        { x, y: a.y },
        { x, y },
        { x: a.x, y },
      ])
    }
  }


  /**
   * Клик по кадру в разделе чёрных зон — добавляет вершину.
   *
   * Если активной зоны нет, начинается новая: так разметка в один клик
   * быстрее, чем «создать зону → нарисовать → завершить» на каждый случай.
   */
  const handleIgnoreClick = (e: React.MouseEvent<HTMLDivElement>) => {
    const p = pointFromClick(e, ignoreImgRef.current)
    if (!p) return

    // Индекс берём из текущего состояния, а сам массив меняем функционально:
    // два быстрых щелчка подряд иначе прочитали бы один и тот же список
    // и второй клик потерялся бы.
    const index = activeIgnoreZone !== null &&
      activeIgnoreZone < form.ignore_zones.length
      ? activeIgnoreZone
      : form.ignore_zones.length

    setForm((current) => {
      if (!current) return current
      const zones = current.ignore_zones.map((zone) => [...zone])
      if (!zones[index]) {
        zones[index] = []
      }
      zones[index] = [...zones[index], p]
      return { ...current, ignore_zones: zones }
    })
    setDirty(true)
    setActiveIgnoreZone(index)
  }

  /**
   * Завершает текущую зону.
   *
   * Незамкнутый полигон (меньше трёх точек) выбрасывается: с двумя точками
   * зоны не существует, и оставлять её в настройках значило бы хранить
   * обещание, которое детектор всё равно не выполнит.
   */
  const finishIgnoreZone = () => {
    if (activeIgnoreZone === null) return
    const zones = form.ignore_zones.filter((zone, index) =>
      index !== activeIgnoreZone || zone.length >= 3)
    patch('ignore_zones', zones)
    setActiveIgnoreZone(null)
  }

  const removeIgnoreZone = (index: number) => {
    patch('ignore_zones', form.ignore_zones.filter((_, i) => i !== index))
    setActiveIgnoreZone(null)
  }

  /**
   * Меняет порог одного класса.
   *
   * Пустое поле удаляет класс из списка — так возвращаются к общему порогу.
   * Значение храним долей (0..1), а вводим процентами: оператор думает
   * процентами, а API и детектор — долями.
   */
  const setClassThreshold = (cls: string, raw: string) => {
    const next: Record<string, number> = { ...(form.class_thresholds || {}) }
    if (raw.trim() === '') {
      delete next[cls]
    } else {
      const percent = Number(raw)
      if (!Number.isFinite(percent)) return
      next[cls] = Math.min(0.99, Math.max(0.01, percent / 100))
    }
    patch('class_thresholds', next)
  }

  const save = async () => {
    setSaving(true)
    try {
      // Полями записи владеет вкладка «Запись»: здесь мы их не отправляем.
      // Иначе правка режима в соседней вкладке затиралась бы при
      // сохранении детекции — форма держит значения, прочитанные при
      // открытии, и они уже устарели.
      const { record_mode, save_snapshots, prebuffer_sec, postbuffer_sec, cooldown_sec, ...detectionOnly } = form
      const res = await detectionAPI.update(cameraId, detectionOnly)
      setForm(toForm(res.data))
      setDirty(false)
      success(t('detectionPanel.detectionSaved'))
      // Пересчитываем счётчик после сохранения: человек только что
      // поправил линию и ждёт, что цифры относятся к ней.
      loadCrossings()
    } catch (e: any) {
      error(e.response?.data?.error || t('detectionPanel.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  // Кадр для разметки линии, зоны номеров и чёрных зон.
  //
  // Везде используется СУБпоток: детектор разбирает именно его, и все
  // координаты (линия, зона, чёрные зоны) заданы в пикселях его кадра.
  // Раньше линия рисовалась по основному кадру: пропорции у потоков разные
  // (1920×1080 против 704×576), и линия на живой камере оказывалась не там,
  // где её нарисовали.
  const detectFrameUrl = zoneSnapshotUrl || snapshotUrl
  // Кадр для зоны номеров. Отдельный от кадра детекции: публикатор вырезает
  // зону номеров из потока, заданного PLATE_SOURCE_STREAM, а детекция может
  // работать с другим потоком. Без этого зона, нарисованная по одному кадру,
  // применялась к другому и попадала не на место.
  const plateFrameUrl = plateSnapshotUrl || detectFrameUrl
  const hasLineImage = Boolean(detectFrameUrl) && form.detect_types.includes('line')
  const hasPlateImage = Boolean(plateFrameUrl) && form.detect_types.includes('plate')
  const hasIgnoreImage = Boolean(detectFrameUrl)

  return (
    <div>
      {/* Заголовок и кнопка сохранения */}
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 16, flexWrap: 'wrap', gap: 8 }}>
        <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
          <Crosshair size={18} style={{ color: 'var(--accent)' }} />
          {t('detectionPanel.title')}
        </h3>
        <button className="btn btn-primary btn-sm" onClick={save} disabled={saving || !dirty}>
          {saving ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
          {dirty ? t('common.save') : t('detectionPanel.saved')}
        </button>
      </div>

      {/* Главный выключатель */}
      <div className="card" style={{ marginBottom: 16, padding: 14, background: form.enabled ? 'rgba(80,200,120,0.08)' : undefined }}>
        <label style={{ display: 'flex', alignItems: 'center', gap: 10, cursor: 'pointer' }}>
          <input
            type="checkbox"
            checked={form.enabled}
            onChange={(e) => patch('enabled', e.target.checked)}
            style={{ width: 18, height: 18, accentColor: 'var(--accent)' }}
          />
          <span style={{ fontWeight: 500 }}>{t('detectionPanel.enabled')}</span>
        </label>
        <p style={{ margin: '6px 0 0 28px', fontSize: 12, color: 'var(--text-secondary)' }}>
          {form.enabled ? t('detectionPanel.enabledHint') : t('detectionPanel.disabledHint')}
        </p>
      </div>

      {/* Типы детекции */}
      <h4 style={{ fontSize: 14, margin: '0 0 8px' }}>{t('detectionPanel.whatToFind')}</h4>
      <div style={{ display: 'grid', gap: 6, marginBottom: 18 }}>
        {/* Переменная цикла переименована в dt: имя t занято функцией перевода.
            Тип "plate" в этом списке не показываем: номерами управляет
            отдельный выбор «кто читает номер» (выше). Две галочки на одно
            действие спорили друг с другом — снятая галочка «Номера»
            возвращалась после сохранения. */}
        {DETECT_TYPES.filter((dt) => dt !== 'plate').map((dt) => (
          <label key={dt} style={{ display: 'flex', alignItems: 'flex-start', gap: 10, cursor: 'pointer', padding: '6px 8px', borderRadius: 6, background: form.detect_types.includes(dt) ? 'rgba(120,140,255,0.08)' : 'transparent' }}>
            <input
              type="checkbox"
              checked={form.detect_types.includes(dt)}
              onChange={() => patch('detect_types', toggleArrayItem(form.detect_types, dt))}
              style={{ marginTop: 3, accentColor: 'var(--accent)' }}
            />
            <span>
              <span style={{ fontSize: 13, fontWeight: 500 }}>{t(DETECT_TYPE_KEYS[dt].label)}</span>
              <span style={{ display: 'block', fontSize: 11, color: 'var(--text-secondary)' }}>{t(DETECT_TYPE_KEYS[dt].hint)}</span>
            </span>
          </label>
        ))}
      </div>

      {/* Классы объектов — показываем только если выбран тип "объекты" */}
      {form.detect_types.includes('object') && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 8px' }}>{t('detectionPanel.objectClasses')}</h4>
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginBottom: 18 }}>
            {OBJECT_CLASSES.map((c) => {
              const active = form.object_classes.includes(c)
              return (
                <button
                  key={c}
                  onClick={() => patch('object_classes', toggleArrayItem(form.object_classes, c))}
                  className={`btn btn-sm ${active ? 'btn-primary' : 'btn-outline'}`}
                  style={{ fontSize: 12, padding: '4px 10px' }}
                >
                  {active && <CheckCircle2 size={12} />}
                  {t(CLASS_KEYS[c])}
                </button>
              )
            })}
          </div>
          {form.object_classes.length === 0 && (
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 12, color: 'var(--warning)', marginTop: -12, marginBottom: 16 }}>
              <AlertCircle size={13} />
              {t('detectionPanel.noClasses')}
            </div>
          )}
        </>
      )}

      {/* Пересечение линии */}
      {form.detect_types.includes('line') && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>{t('detectionPanel.lineTitle')}</h4>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
            {form.line.length === 0 && t('detectionPanel.lineHintEmpty')}
            {form.line.length === 1 && t('detectionPanel.lineHintOne')}
            {form.line.length === 2 && t('detectionPanel.lineHintDone')}
          </p>

          {hasLineImage && (
            <div
              onClick={handleImageClick}
              style={{ position: 'relative', marginBottom: 10, borderRadius: 8, overflow: 'hidden', cursor: 'crosshair', border: '1px solid var(--border)', lineHeight: 0 }}
            >
              <img ref={lineImgRef} src={detectFrameUrl} alt={t('detectionPanel.frameAlt')} style={{ width: '100%', display: 'block', userSelect: 'none' }} draggable={false} onLoad={(e) => {
                // Пропорции берём у загруженного кадра: от них зависит вид
                // стрелки направления, и без перерисовки после загрузки она
                // рисовалась бы по значению по умолчанию.
                const img = e.currentTarget
                if (img.naturalWidth > 0 && img.naturalHeight > 0) {
                  setLineAspect(img.naturalWidth / img.naturalHeight)
                }
              }} />
              <svg
                viewBox="0 0 100 100"
                preserveAspectRatio="none"
                style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }}
              >
                {form.line.length === 2 && (
                  <line
                    x1={form.line[0].x * 100} y1={form.line[0].y * 100}
                    x2={form.line[1].x * 100} y2={form.line[1].y * 100}
                    stroke="var(--accent)" strokeWidth="0.6" vectorEffect="non-scaling-stroke"
                  />
                )}
                {/* Стрелка «вход». Детектор считает входом переход объекта с
                    отрицательной стороны линии на положительную (векторное
                    произведение line_side), то есть движение по нормали
                    (-dy, dx). Без стрелки оператор не знал, где у линии
                    «внутрь», и половина подсчётов шла в обратную сторону.

                    Все координаты — в единицах viewBox (0..100), как и у
                    самой линии. Разные единицы в начале и конце стрелки
                    (проценты против долей) уводили её в угол экрана, и
                    сдвинуть её было нельзя — она рисовалась не там, где
                    линия. */}
                {form.line.length === 2 && (() => {
                  const [p1, p2] = form.line
                  // Вектор линии в пиксельных пропорциях кадра: иначе на
                  // неквадратном кадре нормаль смотрится косой.
                  const dx = (p2.x - p1.x) * lineAspect
                  const dy = p2.y - p1.y
                  const len = Math.hypot(dx, dy) || 1
                  // Единичная нормаль в пиксельной метрике: направление входа.
                  const nx = -dy / len
                  const ny = dx / len
                  const midX = ((p1.x + p2.x) / 2) * 100
                  const midY = ((p1.y + p2.y) / 2) * 100
                  // Длина в единицах по x; по y единица короче в lineAspect
                  // раз (viewBox растянут на весь кадр), поэтому вертикаль
                  // масштабируется отдельно.
                  const step = 7
                  const tipX = midX + nx * step
                  const tipY = midY + ny * step * lineAspect
                  // Плечи стрелки — перпендикуляр к её направлению.
                  const bx = -ny * 2.2
                  const by = nx * 2.2 * lineAspect
                  return (
                    <g>
                      <line
                        x1={midX} y1={midY}
                        x2={tipX} y2={tipY}
                        stroke="var(--success, #34c759)" strokeWidth="0.6"
                        vectorEffect="non-scaling-stroke"
                      />
                      <polygon
                        points={`${tipX},${tipY} ${tipX - nx * step * 0.3 + bx},${tipY - ny * step * 0.3 * lineAspect + by} ${tipX - nx * step * 0.3 - bx},${tipY - ny * step * 0.3 * lineAspect - by}`}
                        fill="var(--success, #34c759)"
                      />
                    </g>
                  )
                })()}
                {form.line.map((p: Point, i: number) => (
                  <circle
                    key={i}
                    cx={p.x * 100} cy={p.y * 100} r="1.6"
                    fill="var(--accent)" stroke="#fff" strokeWidth="0.3"
                    vectorEffect="non-scaling-stroke"
                  />
                ))}
              </svg>
            </div>
          )}

          {!hasLineImage && (
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 12, color: 'var(--text-secondary)', marginBottom: 10 }}>
              <AlertCircle size={13} />
              {t('detectionPanel.frameUnavailable')}
            </div>
          )}

          <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 8, flexWrap: 'wrap' }}>
            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('detectionPanel.directionLabel')}</span>
            <select
              className="input"
              value={form.line_direction}
              onChange={(e) => patch('line_direction', e.target.value as any)}
              style={{ fontSize: 12, padding: '3px 8px', width: 'auto' }}
            >
              <option value="both">{t('detectionPanel.dirBoth')}</option>
              <option value="forward">{t('detectionPanel.dirForward')}</option>
              <option value="backward">{t('detectionPanel.dirBackward')}</option>
            </select>
            {form.line.length === 2 && (
              // Разворот линии, а не отдельная настройка «какая сторона
              // вход»: детектор определяет направление по порядку точек, и
              // поменять его местами — самый предсказуемый способ. Отдельный
              // переключатель пришлось бы согласовывать с порядком точек,
              // и они бы спорили друг с другом.
              <button
                className="btn btn-outline btn-sm"
                onClick={() => patch('line', [form.line[1], form.line[0]] as typeof form.line)}
                style={{ fontSize: 12, padding: '3px 8px' }}
                title={t('detectionPanel.reverseHint')}
              >
                <ArrowLeftRight size={12} />
                {t('detectionPanel.reverseDirection')}
              </button>
            )}
            {form.line.length > 0 && (
              <button className="btn btn-outline btn-sm" onClick={clearLine} style={{ fontSize: 12, padding: '3px 8px' }}>
                <Trash2 size={12} />
                {t('detectionPanel.removeLine')}
              </button>
            )}
          </div>

          {form.line.length === 2 && (
            <p style={{ fontSize: 11, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
              {t('detectionPanel.arrowHint')}
            </p>
          )}

          {/* Счётчик пересечений: показывает, что линия действительно
              считает, а не просто нарисована. Ноль — тоже ответ: значит,
              через линию ещё никто не проходил. */}
          {form.line.length === 2 && crossings && (
            <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 18px' }}>
              {t('detectionPanel.crossingsCount', {
                hours: crossings.hours,
                forward: crossings.forward,
                backward: crossings.backward,
              })}
            </p>
          )}
        </>
      )}

      {/* Скорость машин по двум рубежам.
          Радара у нас нет: скорость считается по времени проезда между
          двумя нарисованными линиями, расстояние между которыми известно.
          Поэтому на кадре — четыре клика (два конца рубежа A, два конца
          рубежа B) и поле «расстояние, м». Появляется только у камер, где
          ищутся объекты: без детекции машин мерить нечего. */}
      {form.detect_types.includes('object') && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
            {t('detectionPanel.speedTitle')}
          </h4>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
            {form.speed.line_a.length < 2 && form.speed.line_b.length === 0 &&
              t('detectionPanel.speedHintEmpty')}
            {form.speed.line_a.length === 1 && t('detectionPanel.speedHintAOne')}
            {form.speed.line_a.length === 2 && form.speed.line_b.length < 2 &&
              t('detectionPanel.speedHintB')}
            {form.speed.line_a.length === 2 && form.speed.line_b.length === 2 &&
              t('detectionPanel.speedHintDone')}
          </p>

          {Boolean(detectFrameUrl) && (
            <div
              onClick={handleSpeedClick}
              style={{ position: 'relative', marginBottom: 10, borderRadius: 8, overflow: 'hidden', cursor: 'crosshair', border: '1px solid var(--border)', lineHeight: 0 }}
            >
              <img ref={speedImgRef} src={detectFrameUrl} alt={t('detectionPanel.frameAlt')} style={{ width: '100%', display: 'block', userSelect: 'none' }} draggable={false} />
              <svg
                viewBox="0 0 100 100"
                preserveAspectRatio="none"
                style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }}
              >
                {form.speed.line_a.length === 2 && (
                  <line
                    x1={form.speed.line_a[0].x * 100} y1={form.speed.line_a[0].y * 100}
                    x2={form.speed.line_a[1].x * 100} y2={form.speed.line_a[1].y * 100}
                    stroke="#0a84ff" strokeWidth="0.6" vectorEffect="non-scaling-stroke"
                  />
                )}
                {form.speed.line_b.length === 2 && (
                  <line
                    x1={form.speed.line_b[0].x * 100} y1={form.speed.line_b[0].y * 100}
                    x2={form.speed.line_b[1].x * 100} y2={form.speed.line_b[1].y * 100}
                    stroke="#f59e0b" strokeWidth="0.6" vectorEffect="non-scaling-stroke"
                  />
                )}
                {[...form.speed.line_a, ...form.speed.line_b].map((p: Point, i: number) => (
                  <circle
                    key={i}
                    cx={p.x * 100} cy={p.y * 100} r="1.6"
                    fill={i < 2 ? '#0a84ff' : '#f59e0b'} stroke="#fff" strokeWidth="0.3"
                    vectorEffect="non-scaling-stroke"
                  />
                ))}
              </svg>
              {/* Подписи рубежей — обычными элементами поверх кадра, а не
                  текстом в SVG: viewBox растянут на весь кадр, и буквы в нём
                  искажались бы по пропорциям. */}
              {form.speed.line_a.length === 2 && (
                <span style={{
                  position: 'absolute',
                  left: `${((form.speed.line_a[0].x + form.speed.line_a[1].x) / 2) * 100}%`,
                  top: `${((form.speed.line_a[0].y + form.speed.line_a[1].y) / 2) * 100}%`,
                  transform: 'translate(-50%, -50%)',
                  fontSize: 11, fontWeight: 700, color: '#fff', lineHeight: 1.4,
                  background: '#0a84ff', padding: '1px 5px', borderRadius: 4,
                }}>A</span>
              )}
              {form.speed.line_b.length === 2 && (
                <span style={{
                  position: 'absolute',
                  left: `${((form.speed.line_b[0].x + form.speed.line_b[1].x) / 2) * 100}%`,
                  top: `${((form.speed.line_b[0].y + form.speed.line_b[1].y) / 2) * 100}%`,
                  transform: 'translate(-50%, -50%)',
                  fontSize: 11, fontWeight: 700, color: '#fff', lineHeight: 1.4,
                  background: '#f59e0b', padding: '1px 5px', borderRadius: 4,
                }}>B</span>
              )}
            </div>
          )}

          <div style={{ display: 'flex', gap: 10, alignItems: 'flex-end', flexWrap: 'wrap', marginBottom: 8 }}>
            <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
              <span style={{ color: 'var(--text-secondary)' }}>
                {t('detectionPanel.speedDistance')}
              </span>
              <input
                className="input" type="number" min={0} max={500} step={0.5}
                style={{ width: 130, fontSize: 13 }}
                value={form.speed.distance_m || ''}
                onChange={(e) => patch('speed', {
                  ...form.speed,
                  distance_m: Math.max(0, Math.min(500, Number(e.target.value) || 0)),
                })}
              />
            </label>
            <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
              <span style={{ color: 'var(--text-secondary)' }}>
                {t('detectionPanel.speedMin')}
              </span>
              <input
                className="input" type="number" min={0} max={400} step={5}
                style={{ width: 110, fontSize: 13 }}
                value={form.speed.min_kmh || ''}
                placeholder="5"
                onChange={(e) => patch('speed', {
                  ...form.speed,
                  min_kmh: Math.max(0, Math.min(400, Number(e.target.value) || 0)),
                })}
              />
            </label>
            <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
              <span style={{ color: 'var(--text-secondary)' }}>
                {t('detectionPanel.speedMax')}
              </span>
              <input
                className="input" type="number" min={0} max={400} step={10}
                style={{ width: 110, fontSize: 13 }}
                value={form.speed.max_kmh || ''}
                placeholder="250"
                onChange={(e) => patch('speed', {
                  ...form.speed,
                  max_kmh: Math.max(0, Math.min(400, Number(e.target.value) || 0)),
                })}
              />
            </label>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13, paddingBottom: 4 }}>
              <input
                type="checkbox" checked={form.speed.enabled}
                onChange={(e) => patch('speed', { ...form.speed, enabled: e.target.checked })}
              />
              {t('detectionPanel.speedEnabled')}
            </label>
            {(form.speed.line_a.length > 0 || form.speed.line_b.length > 0) && (
              <button
                className="btn btn-outline btn-sm"
                onClick={clearSpeedLines}
                style={{ fontSize: 12, padding: '3px 8px', marginBottom: 4 }}
              >
                <Trash2 size={12} />
                {t('detectionPanel.speedClear')}
              </button>
            )}
          </div>

          {form.speed.enabled &&
            (form.speed.line_a.length !== 2 || form.speed.line_b.length !== 2 ||
              form.speed.distance_m < 1) && (
              <p style={{ fontSize: 11, color: 'var(--warning, #f59e0b)', margin: '0 0 8px' }}>
                {t('detectionPanel.speedIncomplete')}
              </p>
            )}
          <p style={{ fontSize: 11, color: 'var(--text-secondary)', margin: '0 0 18px' }}>
            {t('detectionPanel.speedHintAccuracy')}
          </p>
        </>
      )}

      {/* Кто читает номер. Выбор стоит выше зоны и формата: от него
          зависит, нужны ли они вообще — камера ищет номер сама. */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
        {t('detectionPanel.plateSourceTitle')}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
        {t('detectionPanel.plateSourceHint')}
      </p>
      <div style={{ display: 'flex', flexDirection: 'column', gap: 6, marginBottom: 12 }}>
        {(['off', 'server', 'camera', 'both'] as PlateSource[]).map((value) => (
          <label key={value} style={{ display: 'flex', gap: 8, alignItems: 'flex-start', fontSize: 13 }}>
            <input
              type="radio"
              name={`plate-source-${cameraId}`}
              checked={form.plate_source === value}
              onChange={() => setPlateSource(value)}
            />
            <span>
              {t(`detectionPanel.plateSource_${value}`)}
              <span style={{ display: 'block', fontSize: 12, color: 'var(--text-secondary)' }}>
                {t(`detectionPanel.plateSource_${value}_hint`)}
              </span>
            </span>
          </label>
        ))}
      </div>

      {/* Из какого потока брать кадры. Основной поток в разы дороже по
          процессору и памяти, но на субпотоке мелкие объекты не разобрать —
          выбор принадлежит владельцу камеры, а не общему правилу сервера. */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
        {t('detectionPanel.detectSourceTitle')}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
        {t('detectionPanel.detectSourceHint')}
      </p>
      <div style={{ display: 'flex', flexDirection: 'column', gap: 6, marginBottom: 18 }}>
        {(['auto', 'sub', 'main'] as DetectSource[]).map((value) => (
          <label key={value} style={{ display: 'flex', gap: 8, alignItems: 'flex-start', fontSize: 13 }}>
            <input
              type="radio"
              name={`detect-source-${cameraId}`}
              checked={form.detect_source === value}
              onChange={() => patch('detect_source', value)}
            />
            <span>
              {t(`detectionPanel.detectSource_${value}`)}
              <span style={{ display: 'block', fontSize: 12, color: 'var(--text-secondary)' }}>
                {t(`detectionPanel.detectSource_${value}_hint`)}
              </span>
            </span>
          </label>
        ))}
      </div>

      {/* Атрибуты машины. Показываются на КАЖДОЙ камере, а не только там, где
          включено серверное чтение номеров: на камерах с NPU номера читает сама
          камера, и в списке типов детекции пункта «номера» у них нет вовсе —
          атрибуты при этом нужны именно им. Модель mm2 считает марку, модель,
          кузов и цвет по рамке машины и занимает процессор на каждом кадре с
          номером, поэтому решение оставлено владельцу камеры. */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
        {t('detectionPanel.vehicleAttrsTitle')}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
        {t('detectionPanel.vehicleAttrsHint')}
      </p>
      <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13, marginBottom: 18 }}>
        <input
          type="checkbox"
          checked={form.vehicle_attributes}
          onChange={(e) => patch('vehicle_attributes', e.target.checked)}
        />
        <span>{t('detectionPanel.vehicleAttrs')}</span>
      </label>

      {/* Распознавание номеров: зона и правила формата */}
      {form.detect_types.includes('plate') && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>{t('detectionPanel.plateTitle')}</h4>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
            {form.plate_zone.length === 0 && t('detectionPanel.plateHintEmpty')}
            {form.plate_zone.length === 1 && t('detectionPanel.plateHintOne')}
            {form.plate_zone.length >= 3 && t('detectionPanel.plateHintDone')}
          </p>

          {hasPlateImage && (
            <div
              onClick={handleZoneClick}
              style={{ position: 'relative', marginBottom: 10, borderRadius: 8, overflow: 'hidden', cursor: 'crosshair', border: '1px solid var(--border)', lineHeight: 0 }}
            >
              <img ref={zoneImgRef} src={plateFrameUrl} alt={t('detectionPanel.frameAlt')} style={{ width: '100%', display: 'block', userSelect: 'none' }} draggable={false} />
              <svg
                viewBox="0 0 100 100"
                preserveAspectRatio="none"
                style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }}
              >
                {form.plate_zone.length >= 3 && (
                  <polygon
                    points={form.plate_zone.map((p: Point) => `${p.x * 100},${p.y * 100}`).join(' ')}
                    fill="rgba(234, 88, 12, 0.2)"
                    stroke="#ea580c"
                    strokeWidth="0.6"
                    vectorEffect="non-scaling-stroke"
                  />
                )}
                {form.plate_zone.map((p: Point, i: number) => (
                  <circle
                    key={i}
                    cx={p.x * 100} cy={p.y * 100} r="1.6"
                    fill="#ea580c" stroke="#fff" strokeWidth="0.3"
                    vectorEffect="non-scaling-stroke"
                  />
                ))}
              </svg>
            </div>
          )}

          <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 14, flexWrap: 'wrap' }}>
            {form.plate_zone.length > 0 && (
              <button
                className="btn btn-outline btn-sm"
                onClick={() => patch('plate_zone', [])}
                style={{ fontSize: 12, padding: '3px 8px' }}
              >
                <Trash2 size={12} />
                {t('detectionPanel.removeZone')}
              </button>
            )}
          </div>

          <h5 style={{ fontSize: 13, margin: '0 0 6px' }}>{t('detectionPanel.plateFormat')}</h5>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
            {t('detectionPanel.plateFormatHint')}
          </p>

          <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 10, flexWrap: 'wrap' }}>
            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('detectionPanel.patternLabel')}</span>
            <select
              className="input"
              value={detectPatternKey(form.plate_pattern)}
              onChange={(e) => {
                const key = e.target.value
                if (key === 'custom') return
                patch('plate_pattern', PLATE_PATTERNS[key]?.pattern || '')
                if (key !== 'any') {
                  patch('plate_min_length', 8)
                  patch('plate_max_length', key === 'by' ? 7 : 9)
                }
              }}
              style={{ fontSize: 12, padding: '3px 8px', width: 'auto' }}
            >
              {Object.entries(PLATE_PATTERNS).map(([key]) => (
                <option key={key} value={key}>{t(PATTERN_KEYS[key])}</option>
              ))}
              <option value="custom">{t('detectionPanel.patternCustom')}</option>
            </select>
          </div>

          <div style={{ display: 'flex', gap: 10, marginBottom: 10, flexWrap: 'wrap' }}>
            <label style={{ fontSize: 12, color: 'var(--text-secondary)', display: 'flex', alignItems: 'center', gap: 6 }}>
              {t('detectionPanel.lengthFrom')}
              <input
                type="number" min={1} max={20}
                className="input"
                value={form.plate_min_length}
                onChange={(e) => patch('plate_min_length', parseInt(e.target.value) || 1)}
                style={{ width: 60, fontSize: 12, padding: '3px 6px' }}
              />
            </label>
            <label style={{ fontSize: 12, color: 'var(--text-secondary)', display: 'flex', alignItems: 'center', gap: 6 }}>
              {t('detectionPanel.lengthTo')}
              <input
                type="number" min={1} max={20}
                className="input"
                value={form.plate_max_length}
                onChange={(e) => patch('plate_max_length', parseInt(e.target.value) || 20)}
                style={{ width: 60, fontSize: 12, padding: '3px 6px' }}
              />
            </label>
          </div>

          {/* Свой шаблон показываем только когда он выбран или уже задан нестандартный */}
          {detectPatternKey(form.plate_pattern) === 'custom' && (
            <input
              className="input"
              value={form.plate_pattern}
              onChange={(e) => patch('plate_pattern', e.target.value)}
              placeholder="^[ABEKMHOPCTYX]\\d{3}[ABEKMHOPCTYX]{2}\\d{2,3}$"
              style={{ fontFamily: 'monospace', fontSize: 12, marginBottom: 10 }}
            />
          )}

          <h5 style={{ fontSize: 13, margin: '12px 0 6px' }}>
            {t('detectionPanel.ocrThreshold', { value: (form.plate_min_confidence * 100).toFixed(0) })}
          </h5>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
            {t('detectionPanel.ocrHint')}
          </p>
          <input
            type="range" min="0" max="0.9" step="0.05"
            value={form.plate_min_confidence}
            onChange={(e) => patch('plate_min_confidence', parseFloat(e.target.value))}
            style={{ width: '100%', marginBottom: 18, accentColor: 'var(--accent)' }}
          />
        </>
      )}

      {/* Зоны игнорирования.
          Нужны, когда в кадр попадает то, что не интересует: дорога за
          забором, ветки перед объективом, соседний участок. Белой зоной
          такое перекрывать неудобно — чёрные накладываются по одной. */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
        <Crosshair size={14} style={{ verticalAlign: -2, marginRight: 4 }} />
        {t('detectionPanel.ignoreZones')}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
        {t('detectionPanel.ignoreZonesHint')}
      </p>

      {hasIgnoreImage && (
        <div
          onClick={handleIgnoreClick}
          style={{
            position: 'relative', marginBottom: 10, borderRadius: 8,
            overflow: 'hidden', cursor: 'crosshair',
            border: '1px solid var(--border)', lineHeight: 0,
          }}
        >
          <img
            ref={ignoreImgRef}
            src={detectFrameUrl}
            alt={t('detectionPanel.frameAlt')}
            style={{ width: '100%', display: 'block', userSelect: 'none' }}
            draggable={false}
          />
          <svg
            viewBox="0 0 100 100"
            preserveAspectRatio="none"
            style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }}
          >
            {form.ignore_zones.map((zone, zi) => (
              zone.length >= 2 && (
                <polygon
                  key={`z-${zi}`}
                  points={zone.map((p) => `${p.x * 100},${p.y * 100}`).join(' ')}
                  fill={zone.length >= 3 ? 'rgba(239, 68, 68, 0.28)' : 'none'}
                  stroke="#ef4444"
                  strokeWidth="0.6"
                  vectorEffect="non-scaling-stroke"
                />
              )
            ))}
            {form.ignore_zones.map((zone, zi) => zone.map((p, i) => (
              <circle
                key={`p-${zi}-${i}`}
                cx={p.x * 100}
                cy={p.y * 100}
                r="1.3"
                fill="#ef4444"
                stroke="#fff"
                strokeWidth="0.25"
                vectorEffect="non-scaling-stroke"
              />
            )))}
          </svg>
        </div>
      )}

      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', marginBottom: 16 }}>
        <button
          className="btn btn-outline btn-sm"
          onClick={finishIgnoreZone}
          disabled={activeIgnoreZone === null}
          style={{ fontSize: 12, padding: '3px 8px' }}
        >
          {t('detectionPanel.ignoreZoneFinish')}
        </button>
        {form.ignore_zones.length > 0 && (
          <button
            className="btn btn-outline btn-sm"
            onClick={() => { patch('ignore_zones', []); setActiveIgnoreZone(null) }}
            style={{ fontSize: 12, padding: '3px 8px' }}
          >
            <Trash2 size={12} /> {t('detectionPanel.ignoreZoneClear')}
          </button>
        )}
        {form.ignore_zones.map((zone, zi) => (
          <span
            key={zi}
            style={{
              display: 'flex', alignItems: 'center', gap: 6, fontSize: 12,
              padding: '2px 8px', borderRadius: 12,
              border: `1px solid ${zi === activeIgnoreZone ? '#ef4444' : 'var(--border)'}`,
              color: zi === activeIgnoreZone ? '#ef4444' : 'var(--text-secondary)',
            }}
          >
            {t('detectionPanel.ignoreZoneChip', { index: zi + 1, count: zone.length })}
            <button
              onClick={() => removeIgnoreZone(zi)}
              title={t('detectionPanel.ignoreZoneRemove')}
              style={{
                background: 'transparent', border: 'none', cursor: 'pointer',
                color: 'inherit', padding: 0, lineHeight: 1, fontSize: 12,
              }}
            >
              ×
            </button>
          </span>
        ))}
      </div>

      {/* Порог уверенности */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>{t('detectionPanel.confidence', { value: (form.min_confidence * 100).toFixed(0) })}</h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
        {t('detectionPanel.confidenceHint')}
      </p>
      <input
        type="range" min="0.1" max="0.9" step="0.05"
        value={form.min_confidence}
        onChange={(e) => patch('min_confidence', parseFloat(e.target.value))}
        style={{ width: '100%', marginBottom: 18, accentColor: 'var(--accent)' }}
      />

      {/* Пороги по классам.
          Один общий порог заставляет выбирать между пропусками и ложными
          срабатываниями: у кошки и у человека при одном числе ошибки
          разные. Пустое поле — класс считается по общему порогу. */}
      {form.object_classes.length > 0 && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>{t('detectionPanel.classThresholds')}</h4>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 8px' }}>
            {t('detectionPanel.classThresholdsHint', {
              value: (form.min_confidence * 100).toFixed(0),
            })}
          </p>
          <div style={{
            display: 'grid', gap: 6, marginBottom: 18,
            gridTemplateColumns: 'repeat(auto-fill, minmax(170px, 1fr))',
          }}>
            {form.object_classes.map((cls: string) => (
              <label key={cls} style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 12 }}>
                <span style={{ flex: 1, color: 'var(--text-secondary)' }}>{cls}</span>
                <input
                  type="number"
                  min={5} max={95} step={1}
                  className="input"
                  value={form.class_thresholds[cls] !== undefined
                    ? Math.round(form.class_thresholds[cls] * 100)
                    : ''}
                  onChange={(e) => setClassThreshold(cls, e.target.value)}
                  style={{ width: 62, fontSize: 12, padding: '2px 6px' }}
                />
              </label>
            ))}
          </div>
        </>
      )}

      {/* Фильтры точности: отсекают ложные срабатывания по форме объекта */}
      <h4 style={{ fontSize: 14, margin: '0 0 4px' }}>
        <SlidersHorizontal size={14} style={{ verticalAlign: -2, marginRight: 4 }} />
        {t('detectionPanel.filters')}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 10px' }}>
        {t('detectionPanel.filtersHint')}
      </p>

      <h4 style={{ fontSize: 13, margin: '0 0 4px', fontWeight: 500 }}>
        {t('detectionPanel.minArea', { value: (form.min_object_area * 100).toFixed(2) })}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
        {t('detectionPanel.minAreaHint')}
      </p>
      <input
        type="range" min="0" max="0.05" step="0.001"
        value={form.min_object_area}
        onChange={(e) => patch('min_object_area', parseFloat(e.target.value))}
        style={{ width: '100%', marginBottom: 14, accentColor: 'var(--accent)' }}
      />

      <h4 style={{ fontSize: 13, margin: '0 0 4px', fontWeight: 500 }}>
        {t('detectionPanel.aspect', {
          value: form.max_aspect_ratio === 0 ? t('detectionPanel.aspectOff') : `${form.max_aspect_ratio.toFixed(1)}:1`,
        })}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
        {t('detectionPanel.aspectHint')}
      </p>
      <input
        type="range" min="0" max="15" step="0.5"
        value={form.max_aspect_ratio}
        onChange={(e) => patch('max_aspect_ratio', parseFloat(e.target.value))}
        style={{ width: '100%', marginBottom: 14, accentColor: 'var(--accent)' }}
      />

      <h4 style={{ fontSize: 13, margin: '0 0 4px', fontWeight: 500 }}>
        {t('detectionPanel.staticObjects', {
          value: form.static_seconds === 0 ? t('detectionPanel.staticOff') : t('detectionPanel.staticAfter', { sec: form.static_seconds }),
        })}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
        {t('detectionPanel.staticHint')}
      </p>
      <input
        type="range" min="0" max="300" step="10"
        value={form.static_seconds}
        onChange={(e) => patch('static_seconds', parseFloat(e.target.value))}
        style={{ width: '100%', marginBottom: 18, accentColor: 'var(--accent)' }}
      />

      {/* Забытые предметы: предмет, который долго лежит без человека рядом. */}
      <h4 style={{ fontSize: 13, margin: '0 0 4px', fontWeight: 500 }}>
        {t('detectionPanel.abandonedTitle', {
          value: form.abandoned_seconds === 0
            ? t('detectionPanel.abandonedOff')
            : t('detectionPanel.abandonedAfter', { sec: form.abandoned_seconds }),
        })}
      </h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
        {t('detectionPanel.abandonedHint')}
      </p>
      <input
        type="range" min="0" max="600" step="10"
        value={form.abandoned_seconds}
        onChange={(e) => patch('abandoned_seconds', parseFloat(e.target.value))}
        style={{ width: '100%', marginBottom: 8, accentColor: 'var(--accent)' }}
      />
      {form.abandoned_seconds > 0 && (
        <>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 6px' }}>
            {t('detectionPanel.abandonedClassesHint')}
          </p>
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginBottom: 18 }}>
            {ABANDONED_CLASSES.map((c) => {
              const active = form.abandoned_classes.includes(c)
              return (
                <button
                  key={c}
                  onClick={() => patch('abandoned_classes', toggleArrayItem(form.abandoned_classes, c))}
                  className={`btn btn-sm ${active ? 'btn-primary' : 'btn-outline'}`}
                  style={{ fontSize: 12, padding: '4px 10px' }}
                >
                  {active && <CheckCircle2 size={12} />}
                  {CLASS_KEYS[c] ? t(CLASS_KEYS[c]) : c}
                </button>
              )
            })}
          </div>
        </>
      )}

      {/* Условия запуска распознавания лиц */}
      {form.detect_types.includes('face') && (
        <>
          <h4 style={{ fontSize: 14, margin: '0 0 8px' }}>
            <ScanFace size={14} style={{ verticalAlign: -2, marginRight: 4 }} />
            {t('detectionPanel.facesTitle')}
          </h4>

          <label style={{ display: 'flex', alignItems: 'center', gap: 10, cursor: 'pointer', marginBottom: 10 }}>
            <input
              type="checkbox"
              checked={form.face_requires_person}
              onChange={(e) => patch('face_requires_person', e.target.checked)}
              style={{ accentColor: 'var(--accent)' }}
            />
            <span style={{ fontSize: 13 }}>{t('detectionPanel.faceRequiresPerson')}</span>
          </label>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 12px' }}>
            {t('detectionPanel.faceRequiresPersonHint')}
          </p>

          {form.face_requires_person && (
            <>
              <h4 style={{ fontSize: 13, margin: '0 0 4px', fontWeight: 500 }}>
                {t('detectionPanel.faceConfidence', { value: (form.face_min_confidence * 100).toFixed(0) })}
              </h4>
              <input
                type="range" min="0.1" max="0.9" step="0.05"
                value={form.face_min_confidence}
                onChange={(e) => patch('face_min_confidence', parseFloat(e.target.value))}
                style={{ width: '100%', marginBottom: 18, accentColor: 'var(--accent)' }}
              />
            </>
          )}
        </>
      )}

      {/* Настройки записи живут на отдельной вкладке «Запись»: там же
          снимки событий, режим (непрерывный или по детекции) и буферы.
          Здесь их держать было нелогично: запись нужна и там, где детекция
          не настроена вовсе. */}
      <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8, padding: 10, borderRadius: 6, background: 'rgba(120,140,255,0.06)', fontSize: 12 }}>
        <Video size={14} style={{ marginTop: 2, flexShrink: 0, color: 'var(--text-secondary)' }} />
        <span>{t('detectionPanel.recordingMoved')}</span>
      </div>
    </div>
  )
}
