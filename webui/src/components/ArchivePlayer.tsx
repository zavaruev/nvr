import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  Play, Pause, Volume2, VolumeX, Maximize, Minimize, RotateCcw, RotateCw,
  SkipBack, SkipForward, Download, X, ChevronLeft, ChevronRight, Camera,
  Lock, LockOpen, Trash2,
} from 'lucide-react'
import type { DetectionEvent } from '../api/client'
import ArchiveDetectionOverlay from './ArchiveDetectionOverlay'
import ArchiveFilmstrip, { FilmstripModal } from './ArchiveFilmstrip'

/**
 * Плеер архивной записи.
 *
 * Почему свой, а не <video controls>: встроенные элементы управления не
 * умеют главного для архива — показать на шкале, где в этой записи были
 * детекции. Оператор ищет не «минуту 3:20», а «момент, когда прошёл
 * человек», и без отметок ему приходится перематывать наугад.
 *
 * Кроме того здесь видно время САМОЙ записи (настенные часы), а не только
 * позицию от начала: при разборе происшествия нужно сопоставлять время с
 * журналом событий, СКУД и звонков.
 */

interface Props {
  /** Ссылка на файл записи. */
  src: string
  /** Начало записи (ISO). От него считается настенное время. */
  startTime: string
  /** Длительность из базы: пока видео не загрузилось, шкала уже готова. */
  durationSec: number
  /** Детекции внутри этой записи — из них строятся отметки и рамки. */
  events: DetectionEvent[]
  /** Подпись: камера и границы записи. */
  title: string
  /** Цвет дорожки камеры — чтобы плеер совпадал со шкалой дня. */
  color?: string
  /** Какие типы детекций показывать. 'all' — все, 'none' — ни одной. */
  detectionFilter?: string
  /**
   * Секунда внутри записи, с которой начать просмотр.
   *
   * Нужна для перехода из уведомления: оператор приходит по ссылке и должен
   * увидеть сам момент события, а не начало записи, которая может длиться час.
   */
  startAtSec?: number
  onClose: () => void
  onPrev?: () => void
  onNext?: () => void
  onDownload?: () => void
  /**
   * Защита записи от удаления. С защищённой записи очистка по сроку её не
   * снимает, и удалить её кнопкой нельзя — корзина тогда неактивна.
   */
  onToggleProtect?: () => void
  /** Удалить запись вместе с файлом. Подтверждение спрашивает страница. */
  onDelete?: () => void
  /**
   * Перемотка запросами: поток с регистратора нельзя перемотать средствами
   * браузера, поэтому плеер сообщает странице нужную секунду, а та просит
   * новую ссылку с этого места.
   */
  onSeekRequest?: (seconds: number) => void
  protected?: boolean
  /** Идёт запрос по записи (защита/удаление) — кнопки неактивны. */
  busy?: boolean
  /**
   * Основа имени файла для сохранённого кадра: камера и время записи.
   * Пусто — сохраним «cadr_<время>.jpg», это лучше, чем ничего.
   */
  fileNameBase?: string
  /**
   * Вырезать и сохранить фрагмент между двумя отмеченными кадрами.
   * Границы — секунды от начала записи, с долями секунды.
   */
  onSaveClip?: (fromSec: number, toSec: number) => Promise<void> | void
}

/** Шаг перемотки кнопками и стрелками клавиатуры, секунды. */
const SEEK_STEP = 5

/**
 * Длительность кадра по умолчанию, сек (25 кадров/с).
 *
 * Пока видео не проиграло хотя бы пару кадров, частоту взять неоткуда:
 * в MP4 она лежит внутри потока, а не в теге <video>. Значение уточняется
 * на ходу — см. наблюдение за кадрами ниже.
 */
const DEFAULT_FRAME_SEC = 1 / 25

/** Параметры показанного кадра из requestVideoFrameCallback. */
interface FrameMeta {
  /** Время кадра внутри записи, сек. Именно оно, а не currentTime. */
  mediaTime: number
}

/** Элемент <video> с необязательным API наблюдения за кадрами. */
type VideoWithFrames = HTMLVideoElement & {
  requestVideoFrameCallback?: (cb: (now: number, meta: FrameMeta) => void) => number
  cancelVideoFrameCallback?: (handle: number) => void
}

/** Через сколько спрятать элементы управления при воспроизведении. */
const HIDE_CONTROLS_MS = 2600

/** Доступные скорости воспроизведения. */
const SPEEDS = [0.5, 1, 1.5, 2]

/** Дополняет число нулём слева. */
const pad = (n: number) => String(Math.floor(n)).padStart(2, '0')

/** Секунды в «чч:мм:сс» или «мм:сс». */
function fmtClock(totalSeconds: number): string {
  if (!Number.isFinite(totalSeconds) || totalSeconds < 0) return '00:00'
  const s = Math.floor(totalSeconds % 60)
  const m = Math.floor((totalSeconds / 60) % 60)
  const h = Math.floor(totalSeconds / 3600)
  return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`
}

/**
 * Секунды в «мм:сс,дд» — для границ фрагмента.
 *
 * Обычный fmtClock округляет до целых секунд, а фрагмент по кадрам живёт в
 * десятых: «00:04 — 00:05» при длине 0,12 с читается как ошибка.
 */
function fmtClockFine(totalSeconds: number): string {
  if (!Number.isFinite(totalSeconds) || totalSeconds < 0) return '00:00,00'
  const s = Math.floor(totalSeconds % 60)
  const m = Math.floor(totalSeconds / 60)
  const frac = Math.round((totalSeconds - Math.floor(totalSeconds)) * 100)
  return `${pad(m)}:${pad(s)},${pad(frac)}`
}

/** Время на записи: начало плюс позиция, по местным часам. */
function fmtWallClock(startMs: number, offsetSec: number): string {
  if (!Number.isFinite(startMs)) return '—'
  const d = new Date(startMs + offsetSec * 1000)
  return d.toLocaleTimeString(undefined, { hour12: false })
}

/**
 * Тип события детекции: plate, face, line или object.
 *
 * Правило повторяет серверное (calendar.go): в базе лежит КЛАСС объекта
 * (car, person, cat), а тип детекции выводится из класса и метаданных.
 * Без этого фильтр «только лица» не работал бы в плеере, хотя работает
 * на шкале дня.
 */
function eventKind(ev: DetectionEvent): string {
  if (ev.object_class === 'plate') return 'plate'
  if (ev.object_class === 'face') return 'face'
  if (ev.metadata && Object.prototype.hasOwnProperty.call(ev.metadata, 'crossing')) return 'line'
  if (ev.object_class === 'motion') return 'motion'
  return 'object'
}

export default function ArchivePlayer({
  src,
  startTime,
  durationSec,
  events,
  title,
  color,
  detectionFilter = 'all',
  startAtSec = 0,
  onClose,
  onPrev,
  onNext,
  onDownload,
  onToggleProtect,
  onDelete,
  onSeekRequest,
  protected: isProtected = false,
  busy = false,
  fileNameBase,
  onSaveClip,
}: Props) {
  const { t } = useTranslation()
  const videoRef = useRef<HTMLVideoElement | null>(null)
  const boxRef = useRef<HTMLDivElement | null>(null)
  const hideTimer = useRef<ReturnType<typeof setTimeout> | null>(null)

  const [playing, setPlaying] = useState(false)
  const [current, setCurrent] = useState(0)
  // Длительность берём из самого файла, как только он загрузился: значение
  // из базы округлено до секунд и для длинных записей расходится заметно.
  const [duration, setDuration] = useState(durationSec > 0 ? durationSec : 0)
  const [muted, setMuted] = useState(false)
  const [volume, setVolume] = useState(1)
  const [speed, setSpeed] = useState(1)
  const [fullscreen, setFullscreen] = useState(false)
  const [controlsVisible, setControlsVisible] = useState(true)

  // Длительность кадра, сек. Уточняется по реальным кадрам записи: у 25 и
  // 15 кадров/с шаг разный, а «на глаз» его не угадать.
  const frameSecRef = useRef(DEFAULT_FRAME_SEC)
  const [frameSec, setFrameSec] = useState(DEFAULT_FRAME_SEC)
  // Время показанного кадра, сек от начала записи. Опорная точка для шага по
  // кадрам: currentTime — это КУДА перемотали, а не какой кадр виден.
  const frameTimeRef = useRef(0)
  // Разницы времён соседних кадров: по медиане получаем длительность кадра.
  const frameDeltasRef = useRef<number[]>([])

  // Границы фрагмента, отмеченные по кадрам: начало и конец, секунды от
  // начала записи. Храним именно времена кадров, а не «позицию ползунка»:
  // фрагмент должен начинаться с того кадра, который оператор видел.
  const [markA, setMarkA] = useState<number | null>(null)
  const [markB, setMarkB] = useState<number | null>(null)
  const [savingClip, setSavingClip] = useState(false)
  // Раскрытая лента кадров на весь экран.
  const [bigStrip, setBigStrip] = useState(false)

  const startMs = useMemo(() => new Date(startTime).getTime(), [startTime])

  /**
   * Отметки детекций на шкале.
   *
   * События группируются по секунде: детектор пишет одно событие в секунду,
   * и на длинной непрерывной записи их могут быть сотни — столько элементов
   * браузер не отрисует, а глазу и не нужно.
   */
  const marks = useMemo(() => {
    if (detectionFilter === 'none' || duration <= 0) return []
    const seen = new Set<string>()
    const out: { ratio: number; kind: string; time: string }[] = []
    for (const ev of events) {
      const kind = eventKind(ev)
      if (detectionFilter !== 'all' && kind !== detectionFilter) continue
      const offset = (new Date(ev.timestamp).getTime() - startMs) / 1000
      if (!Number.isFinite(offset) || offset < 0 || offset > duration) continue
      const key = String(Math.round(offset))
      if (seen.has(key)) continue
      seen.add(key)
      out.push({
        ratio: offset / duration,
        kind,
        time: fmtWallClock(startMs, offset),
      })
    }
    return out.sort((a, b) => a.ratio - b.ratio)
  }, [events, duration, detectionFilter, startMs])

  const togglePlay = useCallback(() => {
    const v = videoRef.current
    if (!v) return
    if (v.paused) {
      void v.play().catch(() => setPlaying(false))
    } else {
      v.pause()
    }
  }, [])

  const seekBy = useCallback((delta: number) => {
    if (onSeekRequest) {
      onSeekRequest(Math.max(0, Math.min(duration, current + delta)))
      return
    }
    const v = videoRef.current
    if (!v) return
    v.currentTime = Math.max(0, Math.min(v.duration || duration, v.currentTime + delta))
  }, [duration, current, onSeekRequest])

  const seekTo = useCallback((seconds: number) => {
    if (onSeekRequest) {
      onSeekRequest(Math.max(0, Math.min(duration, seconds)))
      return
    }
    const v = videoRef.current
    if (!v) return
    v.currentTime = Math.max(0, Math.min(v.duration || duration, seconds))
  }, [duration, onSeekRequest])

  /**
   * Сдвиг на один кадр.
   *
   * Почему не «currentTime ± 1/fps»: после перемотки браузер показывает кадр,
   * ближайший СЛЕВА, и currentTime остаётся там, куда его поставили — то есть
   * на полкадра правее картинки. Шаг от такого значения через раз попадает в
   * тот же кадр, и кнопка «следующий кадр» выглядит сломанной.
   *
   * Поэтому опираемся на время реально показанного кадра (его отдаёт
   * requestVideoFrameCallback) и просим время ВНУТРИ соседнего кадра:
   * вперёд — на полтора кадра, назад — на полкадра. Так шаг не зависит от
   * того, где именно остановилась перемотка.
   */
  const stepFrame = useCallback((dir: 1 | -1) => {
    const v = videoRef.current
    if (!v) return
    if (!v.paused) v.pause()
    const f = frameSecRef.current
    const anchor = frameTimeRef.current
    // Опорное время могло устареть (например, после перетаскивания шкалы,
    // когда колбэк кадра ещё не пришёл) — тогда считаем от текущей позиции.
    const base = Math.abs(anchor - v.currentTime) < f * 6 ? anchor : v.currentTime
    const target = dir > 0 ? base + f * 1.5 : base - f * 0.5
    seekTo(target)
  }, [seekTo])

  /**
   * Сохраняет текущий кадр в JPEG.
   *
   * Берём его из самого <video>, а не через сервер: браузер уже держит
   * декодированный кадр, и снимок получается ровно тот, который видит
   * оператор — без ещё одного запроса и без ffmpeg на сервере. Кадр
   * сохраняется в натуральном размере записи, а не в размере окна.
   */
  const saveFrame = useCallback(() => {
    const v = videoRef.current
    if (!v || v.videoWidth === 0) return
    const canvas = document.createElement('canvas')
    canvas.width = v.videoWidth
    canvas.height = v.videoHeight
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    ctx.drawImage(v, 0, 0, canvas.width, canvas.height)
    canvas.toBlob((blob) => {
      if (!blob) return
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      const stamp = Number.isFinite(startMs)
        ? new Date(startMs + current * 1000)
            .toLocaleString('sv-SE', { hour12: false })
            .replace(/[: ]/g, '-')
        : String(Math.round(current))
      a.href = url
      a.download = `${fileNameBase || 'kadr'}_${stamp}.jpg`
      a.rel = 'noopener'
      document.body.appendChild(a)
      a.click()
      a.remove()
      // Отзываем ссылку после клика: иначе blob висит в памяти вкладки.
      setTimeout(() => URL.revokeObjectURL(url), 10000)
    }, 'image/jpeg', 0.92)
  }, [current, startMs, fileNameBase])

  /**
   * Время текущего кадра, секунды от начала записи.
   *
   * Именно кадра, а не currentTime: после перемотки браузер показывает кадр
   * левее цели, и «начало фрагмента» уехало бы на полкадра вперёд.
   */
  const currentFrameTime = useCallback(() => {
    const v = videoRef.current
    const f = frameSecRef.current
    const anchor = frameTimeRef.current
    if (!v) return 0
    return Math.abs(anchor - v.currentTime) < f * 6 ? anchor : v.currentTime
  }, [])

  const markStart = useCallback(() => {
    setMarkA(currentFrameTime())
  }, [currentFrameTime])

  const markEnd = useCallback(() => {
    setMarkB(currentFrameTime())
  }, [currentFrameTime])

  const clearMarks = useCallback(() => {
    setMarkA(null)
    setMarkB(null)
  }, [])

  // Границы в правильном порядке: оператор может отметить конец раньше
  // начала, и это не ошибка — тогда просто меняем их местами.
  const clipFrom = markA != null && markB != null ? Math.min(markA, markB) : null
  const clipTo = markA != null && markB != null ? Math.max(markA, markB) : null
  const clipValid = clipFrom != null && clipTo != null && clipTo - clipFrom >= frameSec

  const saveClip = useCallback(async () => {
    if (!onSaveClip || !clipValid || clipFrom == null || clipTo == null) return
    setSavingClip(true)
    try {
      await onSaveClip(clipFrom, clipTo)
    } finally {
      setSavingClip(false)
    }
  }, [onSaveClip, clipValid, clipFrom, clipTo])

  const toggleFullscreen = useCallback(() => {
    const box = boxRef.current
    if (!box) return
    if (document.fullscreenElement) {
      void document.exitFullscreen()
    } else {
      void box.requestFullscreen?.()
    }
  }, [])

  // Наблюдение за показанными кадрами.
  //
  // Даёт две вещи, без которых шаг по кадрам невозможен: время фактически
  // показанного кадра (опора для шага) и реальную частоту записи. Частота у
  // камер разная (15, 20, 25 кадров/с), и зашитое значение давало бы шаг
  // «через кадр» или «в тот же кадр».
  useEffect(() => {
    const v = videoRef.current as VideoWithFrames | null
    if (!v?.requestVideoFrameCallback) return

    let handle = 0
    let stopped = false

    const onFrame = (_now: number, meta: FrameMeta) => {
      const prev = frameTimeRef.current
      const delta = meta.mediaTime - prev
      frameTimeRef.current = meta.mediaTime

      // На паузе время показываем по кадру, а не по позиции перемотки:
      // оператору нужно точное время того, что он видит.
      if (v.paused) setCurrent(meta.mediaTime)

      // Длительность кадра считаем по соседним кадрам одного проигрывания.
      // Первый кадр после перемотки даёт скачок на произвольную величину —
      // такие разницы отбрасываем по границам 4 мс и 200 мс.
      if (delta > 0.004 && delta < 0.2) {
        const list = frameDeltasRef.current
        list.push(delta)
        if (list.length > 25) list.shift()
        const sorted = [...list].sort((a, b) => a - b)
        const median = sorted[Math.floor(sorted.length / 2)]
        if (Math.abs(median - frameSecRef.current) > 0.002) {
          frameSecRef.current = median
          // Состояние нужно только для подписи кнопок, поэтому округляем до
          // целых кадров в секунду: иначе перерисовка на каждый кадр.
          setFrameSec(median)
        }
      }

      if (!stopped) handle = v.requestVideoFrameCallback!(onFrame)
    }

    handle = v.requestVideoFrameCallback(onFrame)
    return () => {
      stopped = true
      v.cancelVideoFrameCallback?.(handle)
    }
  }, [])

  // Состояние полноэкранного режима меняется и по Esc — следим за событием
  // браузера, а не только за своей кнопкой.
  useEffect(() => {
    const onChange = () => setFullscreen(Boolean(document.fullscreenElement))
    document.addEventListener('fullscreenchange', onChange)
    return () => document.removeEventListener('fullscreenchange', onChange)
  }, [])

  /** Показывает элементы управления и запускает таймер их скрытия. */
  const revealControls = useCallback(() => {
    setControlsVisible(true)
    if (hideTimer.current) clearTimeout(hideTimer.current)
    hideTimer.current = setTimeout(() => {
      // Прячем только во время воспроизведения: на паузе элементы нужны.
      if (videoRef.current && !videoRef.current.paused) setControlsVisible(false)
    }, HIDE_CONTROLS_MS)
  }, [])

  useEffect(() => () => {
    if (hideTimer.current) clearTimeout(hideTimer.current)
  }, [])

  // Клавиатура: пробел и стрелки — основной способ работы с архивом.
  // Не перехватываем, когда фокус в поле ввода: там стрелки нужны полю.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null
      const tag = target?.tagName?.toLowerCase()
      if (tag === 'input' || tag === 'select' || tag === 'textarea') return

      switch (e.key) {
        case ' ':
          e.preventDefault()
          togglePlay()
          break
        case 'ArrowLeft':
          e.preventDefault()
          // С Shift — по кадрам: так шагают в монтажных программах, и
          // оператору не нужно отпускать стрелки, чтобы попасть в кадр.
          if (e.shiftKey) stepFrame(-1)
          else seekBy(-SEEK_STEP)
          break
        case 'ArrowRight':
          e.preventDefault()
          if (e.shiftKey) stepFrame(1)
          else seekBy(SEEK_STEP)
          break
        // Запятая и точка — привычный шаг по кадрам в видеоредакторах.
        case ',':
        case '<':
          e.preventDefault()
          stepFrame(-1)
          break
        case '.':
        case '>':
          e.preventDefault()
          stepFrame(1)
          break
        case 'm':
        case 'M':
          setMuted((m) => !m)
          break
        // Снимок кадра — как «s» в плеерах: то, что видно, в файл.
        case 's':
        case 'S':
          saveFrame()
          break
        // I и O — начало и конец фрагмента, как в монтажных программах.
        case 'i':
        case 'I':
          markStart()
          break
        case 'o':
        case 'O':
          markEnd()
          break
        case 'x':
        case 'X':
          clearMarks()
          break
        case 'f':
        case 'F':
          toggleFullscreen()
          break
        case 'Escape':
          if (!document.fullscreenElement) onClose()
          break
        default:
          return
      }
      revealControls()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [togglePlay, seekBy, stepFrame, saveFrame, markStart, markEnd, clearMarks,
      toggleFullscreen, onClose, revealControls])

  // Громкость и скорость применяем к самому элементу: React не управляет
  // ими через атрибуты после загрузки.
  useEffect(() => {
    const v = videoRef.current
    if (!v) return
    v.muted = muted
    v.volume = volume
    v.playbackRate = speed
  }, [muted, volume, speed])

  const progress = duration > 0 ? Math.min(1, current / duration) : 0

  return (
    <div
      ref={boxRef}
      onMouseMove={revealControls}
      onMouseLeave={() => {
        if (playing) setControlsVisible(false)
      }}
      style={{
        position: 'relative',
        background: '#000',
        borderRadius: 'var(--radius)',
        overflow: 'hidden',
        // В полноэкранном режиме картинка должна занять весь экран, а не
        // остаться в прежних 420 пикселях высоты.
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
        minHeight: 240,
      }}
    >
      <video
        ref={videoRef}
        src={src}
        autoPlay
        playsInline
        onClick={togglePlay}
        onPlay={() => {
          setPlaying(true)
          revealControls()
        }}
        onPause={() => {
          setPlaying(false)
          setControlsVisible(true)
        }}
        onTimeUpdate={(e) => setCurrent(e.currentTarget.currentTime)}
        onLoadedMetadata={(e) => {
          const d = e.currentTarget.duration
          // У потока регистратора длительность в метаданных — размер уже
          // принятого буфера (растёт по мере просмотра), а не длина записи.
          if (!onSeekRequest && Number.isFinite(d) && d > 0) setDuration(d)

          // Перематываемся на момент события. Делаем это здесь, а не в
          // обработчике времени: до загрузки метаданных файл не знает своей
          // длительности, и присвоение currentTime теряется.
          if (startAtSec > 0) {
            const limit = Number.isFinite(d) && d > 0 ? d : startAtSec
            e.currentTarget.currentTime = Math.min(startAtSec, Math.max(0, limit - 0.5))
            setCurrent(e.currentTarget.currentTime)
          }
        }}
        onEnded={() => {
          setPlaying(false)
          setControlsVisible(true)
        }}
        style={{
          width: '100%',
          maxHeight: fullscreen ? '100vh' : 460,
          display: 'block',
          cursor: 'pointer',
          background: '#000',
        }}
      />

      {/* Рамки детекций. Компонент сам считает время кадра по позиции
          воспроизведения, поэтому здесь достаточно передать ссылку. */}
      {events.length > 0 && (
        <ArchiveDetectionOverlay startTime={startTime} events={events} videoRef={videoRef} />
      )}

      {/* Верхняя полоса: что за запись и кнопки окон. Видна всегда при
          наведении, чтобы не терять контекст при перемотке. */}
      <div
        style={{
          position: 'absolute',
          top: 0,
          left: 0,
          right: 0,
          display: 'flex',
          alignItems: 'center',
          gap: 10,
          padding: '10px 12px',
          background: 'linear-gradient(180deg, rgba(0,0,0,0.75), rgba(0,0,0,0))',
          opacity: controlsVisible ? 1 : 0,
          transition: 'opacity 0.2s',
          pointerEvents: controlsVisible ? 'auto' : 'none',
        }}
      >
        {color && (
          <span style={{ width: 8, height: 8, borderRadius: '50%', background: color, flexShrink: 0 }} />
        )}
        <span style={{ color: '#fff', fontWeight: 600, fontSize: 14 }}>{title}</span>

        <div style={{ marginLeft: 'auto', display: 'flex', gap: 6, alignItems: 'center' }}>
          {onPrev && (
            <button className="btn btn-outline btn-sm" onClick={onPrev} title={t('recordingsPage.playerPrev')}>
              <SkipBack size={13} />
            </button>
          )}
          {onNext && (
            <button className="btn btn-outline btn-sm" onClick={onNext} title={t('recordingsPage.playerNext')}>
              <SkipForward size={13} />
            </button>
          )}
          <button
            className="btn btn-outline btn-sm"
            onClick={saveFrame}
            title={t('recordingsPage.playerSaveFrame')}
          >
            <Camera size={13} />
          </button>
          {onDownload && (
            <button className="btn btn-outline btn-sm" onClick={onDownload} title={t('recordingsPage.downloadHint')}>
              <Download size={13} />
            </button>
          )}
          {onToggleProtect && (
            <button
              className="btn btn-outline btn-sm"
              disabled={busy}
              onClick={onToggleProtect}
              title={isProtected
                ? t('recordingsPage.unprotect')
                : t('recordingsPage.protect')}
            >
              {isProtected ? <Lock size={13} /> : <LockOpen size={13} />}
            </button>
          )}
          {onDelete && (
            <button
              className="btn btn-outline btn-sm"
              disabled={busy || isProtected}
              onClick={onDelete}
              title={isProtected
                ? t('recordingsPage.protectedHint')
                : t('recordingsPage.delete')}
            >
              <Trash2 size={13} />
            </button>
          )}
          <button className="btn btn-outline btn-sm" onClick={onClose} title={t('recordingsPage.playerClose')}>
            <X size={13} />
          </button>
        </div>
      </div>

      {/* Нижняя полоса: шкала с отметками и управление. */}
      <div
        style={{
          position: 'absolute',
          left: 0,
          right: 0,
          bottom: 0,
          padding: '26px 12px 10px',
          background: 'linear-gradient(0deg, rgba(0,0,0,0.85), rgba(0,0,0,0))',
          opacity: controlsVisible ? 1 : 0,
          transition: 'opacity 0.2s',
          pointerEvents: controlsVisible ? 'auto' : 'none',
        }}
      >
        {/* Лента кадров вокруг текущего места — только на паузе: во время
            воспроизведения она менялась бы каждую секунду и жгла процессор
            на перемотках скрытого <video>. */}
        {!playing && duration > 0 && (
          <ArchiveFilmstrip
            src={src}
            centerSec={current}
            duration={duration}
            onPick={(sec) => seekTo(sec)}
            onExpand={() => setBigStrip(true)}
          />
        )}

        {/* Шкала. Клик по любому месту перематывает: это привычнее, чем
            тянуть маленький ползунок. Отметки — кнопки поверх шкалы. */}
        <div
          onClick={(e) => {
            const rect = e.currentTarget.getBoundingClientRect()
            const ratio = rect.width > 0 ? (e.clientX - rect.left) / rect.width : 0
            seekTo(ratio * duration)
          }}
          style={{
            position: 'relative',
            height: 18,
            display: 'flex',
            alignItems: 'center',
            cursor: 'pointer',
          }}
        >
          <div style={{ position: 'absolute', left: 0, right: 0, height: 4, borderRadius: 2, background: 'rgba(255,255,255,0.25)' }} />
          <div
            style={{
              position: 'absolute',
              left: 0,
              width: `${progress * 100}%`,
              height: 4,
              borderRadius: 2,
              background: color || '#2f81f7',
            }}
          />

          {/* Отметки детекций: короткие штрихи над шкалой. По ним видно,
              где искать, ещё до перемотки. */}
          {marks.map((m, i) => (
            <button
              key={`${m.time}-${i}`}
              title={`${m.time} · ${t(`recordingsPage.mark${m.kind.charAt(0).toUpperCase() + m.kind.slice(1)}`)}`}
              onClick={(e) => {
                e.stopPropagation()
                seekTo(m.ratio * duration)
              }}
              style={{
                position: 'absolute',
                left: `${m.ratio * 100}%`,
                top: 0,
                width: 3,
                height: 8,
                marginLeft: -1,
                padding: 0,
                border: 'none',
                borderRadius: 1,
                background: m.kind === 'motion' ? '#ff9f0a' : '#ffd60a',
                cursor: 'pointer',
              }}
            />
          ))}

          {/* Выделенный фрагмент: полоса между отмеченными кадрами. Видно,
              что именно уйдёт в файл, ещё до нажатия «сохранить». */}
          {clipFrom != null && clipTo != null && duration > 0 && (
            <div
              style={{
                position: 'absolute',
                left: `${(clipFrom / duration) * 100}%`,
                width: `${Math.max(0.4, ((clipTo - clipFrom) / duration) * 100)}%`,
                top: 2,
                height: 14,
                background: 'rgba(255,214,10,0.28)',
                borderLeft: '2px solid #ffd60a',
                borderRight: '2px solid #ffd60a',
                borderRadius: 2,
                pointerEvents: 'none',
              }}
            />
          )}

          {/* Ползунок текущей позиции. */}
          <div
            style={{
              position: 'absolute',
              left: `${progress * 100}%`,
              width: 12,
              height: 12,
              marginLeft: -6,
              borderRadius: '50%',
              background: '#fff',
              boxShadow: '0 0 4px rgba(0,0,0,0.6)',
            }}
          />
        </div>

        {/* flexWrap: кнопок стало больше (шаг по кадрам), и на узком окне
            строка управления переносится, а не уезжает за правый край. */}
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 6, color: '#fff', flexWrap: 'wrap', rowGap: 6 }}>
          <button className="btn btn-outline btn-sm" onClick={togglePlay} title={t('recordingsPage.playerPlay')}>
            {playing ? <Pause size={14} /> : <Play size={14} />}
          </button>
          <button className="btn btn-outline btn-sm" onClick={() => seekBy(-SEEK_STEP)} title={t('recordingsPage.playerBack')}>
            <RotateCcw size={13} />
          </button>
          <button className="btn btn-outline btn-sm" onClick={() => seekBy(SEEK_STEP)} title={t('recordingsPage.playerForward')}>
            <RotateCw size={13} />
          </button>

          {/* Шаг по кадрам: разбор момента, когда нужно увидеть, что именно
              произошло между двумя секундами. Пять секунд для этого слишком
              грубо, а точность важна — номер машины, лицо, момент удара. */}
          <button
            className="btn btn-outline btn-sm"
            onClick={() => stepFrame(-1)}
            title={t('recordingsPage.playerFrameBack', { fps: Math.round(1 / frameSec) })}
          >
            <ChevronLeft size={13} />
          </button>
          <button
            className="btn btn-outline btn-sm"
            onClick={() => stepFrame(1)}
            title={t('recordingsPage.playerFrameForward', { fps: Math.round(1 / frameSec) })}
          >
            <ChevronRight size={13} />
          </button>

          {/* Фрагмент по двум кадрам. Отметки ставятся по времени кадра, а
              не по позиции перемотки, поэтому и вырезается ровно то, что
              оператор видел. */}
          <button
            className="btn btn-outline btn-sm"
            onClick={markStart}
            title={t('recordingsPage.playerMarkStart')}
            style={{ color: markA != null ? '#ffd60a' : undefined }}
          >
            A
          </button>
          <button
            className="btn btn-outline btn-sm"
            onClick={markEnd}
            title={t('recordingsPage.playerMarkEnd')}
            style={{ color: markB != null ? '#ffd60a' : undefined }}
          >
            B
          </button>
          {(markA != null || markB != null) && (
            <button
              className="btn btn-outline btn-sm"
              onClick={clearMarks}
              title={t('recordingsPage.playerMarkClear')}
            >
              <X size={13} />
            </button>
          )}
          {onSaveClip && clipValid && (
            <button
              className="btn btn-primary btn-sm"
              onClick={() => void saveClip()}
              disabled={savingClip}
              title={t('recordingsPage.playerSaveClip')}
            >
              {savingClip ? '…' : t('recordingsPage.playerSaveClipShort')}
            </button>
          )}

          {/* Два времени рядом: позиция в записи и настенные часы. Второе
              нужно, чтобы сопоставить кадр с журналом событий. */}
          <span style={{ fontSize: 12, fontVariantNumeric: 'tabular-nums', whiteSpace: 'nowrap' }}>
            {fmtClock(current)} / {fmtClock(duration)}
            <span style={{ color: 'rgba(255,255,255,0.65)', marginLeft: 8 }}>
              {fmtWallClock(startMs, current)}
            </span>
            {/* Номер кадра — чтобы можно было сказать «кадр 1287» и вернуться
                к нему же: время с точностью до секунды для этого мало. */}
            <span style={{ color: 'rgba(255,255,255,0.5)', marginLeft: 8 }}>
              {t('recordingsPage.playerFrameNumber', {
                n: Math.round(current / frameSec) + 1,
              })}
            </span>
            {/* Границы фрагмента: что именно уйдёт в файл. */}
            {clipFrom != null && clipTo != null && (
              <span style={{ color: '#ffd60a', marginLeft: 8 }}>
                {t('recordingsPage.clipRange', {
                  from: fmtClockFine(clipFrom),
                  to: fmtClockFine(clipTo),
                  sec: Math.round((clipTo - clipFrom) * 100) / 100,
                })}
              </span>
            )}
          </span>

          <div style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 8 }}>
            <button className="btn btn-outline btn-sm" onClick={() => setMuted((m) => !m)} title={t('recordingsPage.playerMute')}>
              {muted || volume === 0 ? <VolumeX size={14} /> : <Volume2 size={14} />}
            </button>
            <input
              type="range"
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              onChange={(e) => {
                const v = Number(e.target.value)
                setVolume(v)
                setMuted(v === 0)
              }}
              style={{ width: 80, accentColor: color || '#2f81f7' }}
            />
            <select
              className="input"
              value={speed}
              onChange={(e) => setSpeed(Number(e.target.value))}
              title={t('recordingsPage.playerSpeed')}
              style={{ fontSize: 12, padding: '2px 6px', width: 'auto' }}
            >
              {SPEEDS.map((s) => (
                <option key={s} value={s}>{s}×</option>
              ))}
            </select>
            <button className="btn btn-outline btn-sm" onClick={toggleFullscreen} title={t('recordingsPage.playerFullscreen')}>
              {fullscreen ? <Minimize size={14} /> : <Maximize size={14} />}
            </button>
          </div>
        </div>
      </div>

      {/* Полноэкранная лента: вся запись сеткой кадров, для длинных участков. */}
      {bigStrip && (
        <FilmstripModal
          src={src}
          centerSec={current}
          duration={duration}
          markA={markA}
          markB={markB}
          onPick={(sec) => {
            seekTo(sec)
            setBigStrip(false)
          }}
          onMarkStart={(sec) => {
            setMarkA(sec)
            seekTo(sec)
          }}
          onMarkEnd={(sec) => {
            setMarkB(sec)
            seekTo(sec)
          }}
          onClose={() => setBigStrip(false)}
        />
      )}
    </div>
  )
}
