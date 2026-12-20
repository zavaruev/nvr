import { useState, useEffect, useMemo, useCallback } from 'react'
import { useTranslation } from 'react-i18next'
import { camerasAPI, type Camera, type StreamInfo } from '../api/client'
import LivePlayer from '../components/LivePlayer'
import UnifiedCameraPlayer from '../components/UnifiedCameraPlayer'
import LiveOsd from '../components/LiveOsd'
import DetectionOverlay from '../components/DetectionOverlay'
import { useToast } from '../context/ToastContext'
import { LayoutGrid, X, Maximize2, Minimize2, Check, Loader2, RefreshCw } from 'lucide-react'

/**
 * Размеры сетки. Пользователь выбирает вручную.
 *
 * Верхняя граница — 6×6 (36 камер). Больше смысла нет: даже на 4K-мониторе
 * ячейка выходит меньше 320 пикселей, и разглядеть в ней что-либо нельзя.
 * К тому же каждая ячейка — это отдельный декодер видео, и на слабой машине
 * десятки потоков её положат.
 */
const GRID_SIZES = [
  { cols: 1, rows: 1, label: '1×1' },
  { cols: 2, rows: 2, label: '2×2' },
  { cols: 3, rows: 3, label: '3×3' },
  { cols: 4, rows: 4, label: '4×4' },
  { cols: 5, rows: 5, label: '5×5' },
  { cols: 6, rows: 6, label: '6×6' },
]

/**
 * Сколько плееров запускать одновременно.
 *
 * Каждый плеер — это соединение с сервером и декодирование видео.
 * Если запустить все сразу, они конкурируют за канал, и вместо
 * последовательного появления картинок получается долгое ожидание
 * с последующими рывками у всех сразу.
 *
 * Порционное подключение даёт предсказуемый результат: оператор видит,
 * как ячейки наполняются одна за другой.
 */
const PLAYER_CONCURRENCY = 3

/** Сколько камер максимум можно поставить в сетку 6×6. */
const MAX_TILES = 36

/**
 * Ключи для сохранения раскладки.
 *
 * Набор камер и размер сетки держим в localStorage: оператор расставляет
 * камеры один раз, и после перезахода страницы раскладка остаётся той же.
 * Без этого при каждом открытии приходилось бы отмечать всё заново.
 *
 * Хранится только идентификаторы камер — не секрет, поэтому защищённое
 * хранилище здесь не нужно (в отличие от токена доступа).
 */
const STORAGE_CAMERAS = 'grid.selectedCameras'
const STORAGE_SIZE = 'grid.sizeIndex'
// Выбранное качество по камерам. По умолчанию в сетке играет доп. поток:
// он легче, и стена из основных потоков кладёт и сеть, и машину. Оператор
// может вернуть основной поток конкретной камере — выбор запоминаем.
const STORAGE_QUALITY = 'grid.streamQuality'

type GridStream = 'main' | 'sub'

function loadSavedQuality(): Record<string, GridStream> {
  try {
    const raw = localStorage.getItem(STORAGE_QUALITY)
    if (!raw) return {}
    const parsed = JSON.parse(raw)
    if (!parsed || typeof parsed !== 'object') return {}
    const out: Record<string, GridStream> = {}
    for (const [id, v] of Object.entries(parsed)) {
      if (v === 'main' || v === 'sub') out[id] = v
    }
    return out
  } catch {
    return {}
  }
}

function loadSavedCameras(): string[] {
  try {
    const raw = localStorage.getItem(STORAGE_CAMERAS)
    if (!raw) return []
    const parsed = JSON.parse(raw)
    return Array.isArray(parsed) ? parsed.filter((x) => typeof x === 'string') : []
  } catch {
    return []
  }
}

function loadSavedSizeIndex(): number {
  try {
    const raw = localStorage.getItem(STORAGE_SIZE)
    const n = raw ? parseInt(raw, 10) : 1
    return Number.isInteger(n) && n >= 0 && n < GRID_SIZES.length ? n : 1
  } catch {
    return 1
  }
}

interface GridCell {
  cameraId: string | null
}

/**
 * На сколько секунд задержать показ рамок при просмотре по HLS.
 *
 * HLS отдаёт картинку с задержкой в несколько секунд, и без поправки рамка
 * оказалась бы впереди объекта. Четыре секунды — обычная задержка HLS без
 * режима низкой задержки; значение плавает, поэтому это поправка «примерно».
 */
const HLS_OVERLAY_LAG_SECONDS = 4

export default function GridPage() {  const toast = useToast()
  const { t } = useTranslation()

  const [cameras, setCameras] = useState<Camera[]>([])
  const [loading, setLoading] = useState(true)
  // Ошибка загрузки списка камер. Показываем её в панели вместе с кнопкой
  // «Повторить»: пустой список и вечная «Загрузка…» неотличимы от сбоя.
  const [loadError, setLoadError] = useState(false)
  // Меняется кнопкой «Повторить» — перезапускает эффект загрузки.
  const [reloadKey, setReloadKey] = useState(0)
  const [gridIndex, setGridIndex] = useState(loadSavedSizeIndex)
  const [selected, setSelected] = useState<string[]>(loadSavedCameras)
  // Какое качество выбрано для конкретной камеры (main/sub). Нет записи —
  // играем доп. поток, если он у камеры есть.
  const [quality, setQuality] = useState<Record<string, GridStream>>(loadSavedQuality)
  // Какая ячейка развёрнута. null означает, что разворота нет.
  const [expandedId, setExpandedId] = useState<string | null>(null)
  // Транспорт развёрнутого просмотра. От него зависит, можно ли рисовать
  // наложение детекций: у HLS картинка отстаёт на несколько секунд, и рамка
  // «по последнему событию» оказалась бы впереди объекта.
  const [expandedTransport, setExpandedTransport] = useState<'webrtc' | 'mse' | null>(null)
  const [streams, setStreams] = useState<Record<string, StreamInfo>>({})
  // Качество развёрнутого просмотра: null — «по умолчанию» (основной, если
  // он есть). Сбрасывается при открытии другой камеры.
  const [expandedStream, setExpandedStream] = useState<GridStream | null>(null)
  // Какие камеры уже можно запускать. Храним id, а не номер позиции:
  // при удалении камеры скрытая камера сдвигалась в освободившуюся
  // ячейку и стартовала без очереди. Множество id сохраняет готовность
  // уже играющих плиток и не пропускает новую камеру вперёд таймера.
  const [readyIds, setReadyIds] = useState<Set<string>>(() => new Set())

  const grid = GRID_SIZES[gridIndex]
  const totalCells = grid.cols * grid.rows

  // Сохраняем раскладку при изменениях — оператору не приходится
  // расставлять камеры заново после перезахода страницы.
  useEffect(() => {
    try {
      localStorage.setItem(STORAGE_CAMERAS, JSON.stringify(selected))
    } catch {
      // Хранилище может быть недоступно (приватный режим браузера).
      // Это не повод ломать страницу — просто не сохраним.
    }
  }, [selected])

  useEffect(() => {
    try {
      localStorage.setItem(STORAGE_SIZE, String(gridIndex))
    } catch {
      // То же: сохранение необязательно.
    }
  }, [gridIndex])

  useEffect(() => {
    try {
      localStorage.setItem(STORAGE_QUALITY, JSON.stringify(quality))
    } catch {
      // То же: сохранение необязательно.
    }
  }, [quality])

  useEffect(() => {
    let cancelled = false

    const load = async () => {
      setLoading(true)
      setLoadError(false)
      try {
        const res = await camerasAPI.list()
        if (cancelled) return
        const list = res.data || []
        setCameras(list)

        // Убираем из сохранённого набора камеры, которых больше нет.
        // Иначе после удаления камеры её идентификатор оставался бы в
        // раскладке, занимал ячейку и сбивал нумерацию порядка.
        const alive = new Set(list.map((c) => c.id))
        setSelected((prev) => {
          const filtered = prev.filter((id) => alive.has(id))
          return filtered.length === prev.length ? prev : filtered
        })
      } catch {
        if (!cancelled) {
          setLoadError(true)
          toast.error(t('gridPage.loadFailed'))
        }
      } finally {
        if (!cancelled) setLoading(false)
      }
    }

    load()
    return () => { cancelled = true }
  }, [toast, t, reloadKey])

  // Камеры, выбранные для показа. Порядок сохраняем тот, в котором их
  // отметили: оператор расставляет важные камеры первыми, и после
  // перезагрузки страницы раскладка остаётся прежней.
  const selectedCameras = useMemo(() => {
    const byId = new Map(cameras.map((c) => [c.id, c]))
    return selected
      .map((id) => byId.get(id))
      .filter((c): c is Camera => Boolean(c))
  }, [cameras, selected])

  // Загружаем адреса потоков для выбранных камер.
  //
  // Делаем это одним заходом, а не в каждой ячейке: так запросов меньше,
  // и адреса готовы до того, как плееры начнут подключаться.
  useEffect(() => {
    let cancelled = false

    const load = async () => {
      const missing = selectedCameras.filter((c) => !streams[c.id])
      if (missing.length === 0) return

      // По несколько за раз: при 36 камерах разом сервер получает
      // полсотни одновременных запросов и начинает отвечать медленно.
      for (let i = 0; i < missing.length; i += 4) {
        const batch = missing.slice(i, i + 4)
        const results = await Promise.all(
          batch.map(async (c) => {
            try {
              const res = await camerasAPI.getStream(c.id)
              return [c.id, res.data] as const
            } catch {
              return null
            }
          }),
        )
        if (cancelled) return
        setStreams((prev) => {
          const next = { ...prev }
          for (const r of results) {
            if (r) next[r[0]] = r[1]
          }
          return next
        })
      }
    }

    load()
    return () => { cancelled = true }
  }, [selectedCameras, streams])

  // Камеры, которые реально видны в текущей сетке, в порядке показа.
  const visibleCameras = useMemo(
    () => selectedCameras.slice(0, totalCells),
    [selectedCameras, totalCells],
  )
  const visibleIdSet = useMemo(
    () => new Set(visibleCameras.map((c) => c.id)),
    [visibleCameras],
  )

  // Убираем из готовых камеры, ушедшие из сетки. Остальные сохраняют
  // готовность: при удалении камеры или уменьшении сетки их плееры
  // не перезапускаются.
  useEffect(() => {
    setReadyIds((prev) => {
      let changed = false
      const next = new Set<string>()
      for (const id of prev) {
        if (visibleIdSet.has(id)) next.add(id)
        else changed = true
      }
      return changed ? next : prev
    })
  }, [visibleIdSet])

  /**
   * Постепенно добавляет видимые камеры в готовые к запуску.
   *
   * Первые PLAYER_CONCURRENCY камер стартуют через 400 мс, следующие —
   * реже, через 1200 мс: основные потоки уже идут, и нагружать канал
   * резко не стоит. Готовность по id не зависит от позиции, поэтому
   * скрытая камера, попавшая в сетку после удаления, тоже ждёт очереди.
   */
  useEffect(() => {
    const pending = visibleCameras.filter((c) => !readyIds.has(c.id))
    if (pending.length === 0) return

    const delay =
      readyIds.size >= PLAYER_CONCURRENCY && readyIds.size > 0 ? 1200 : 400
    const timer = setTimeout(() => {
      setReadyIds((prev) => {
        const id = pending[0].id
        if (prev.has(id)) return prev
        return new Set(prev).add(id)
      })
    }, delay)
    return () => clearTimeout(timer)
  }, [visibleCameras, readyIds])

  /** Отмечает или снимает камеру для показа в сетке. */
  const toggleCamera = useCallback((id: string) => {
    setSelected((prev) => {
      if (prev.includes(id)) {
        return prev.filter((x) => x !== id)
      }
      if (prev.length >= MAX_TILES) {
        toast.info(t('gridPage.limitInfo', { max: MAX_TILES }))
        return prev
      }
      return [...prev, id]
    })
  }, [toast, t])

  /** Строит раскладку: выбранные камеры по порядку, остальные пустые. */
  const cells = useMemo<GridCell[]>(() => {
    const list: GridCell[] = selectedCameras.map((c) => ({ cameraId: c.id }))
    while (list.length < totalCells) {
      list.push({ cameraId: null })
    }
    return list.slice(0, totalCells)
  }, [selectedCameras, totalCells])

  /** Камера, которую показываем развёрнутой. */
  const expandedCamera = useMemo(
    () => cameras.find((c) => c.id === expandedId) || null,
    [cameras, expandedId],
  )

  // Развёрнутый просмотр по умолчанию играет основной поток (там важно
  // качество), но у камеры без основного потока — дополнительный. Ручной
  // выбор живёт до закрытия разворота: открыл заново — снова основной.
  useEffect(() => {
    setExpandedStream(null)
  }, [expandedId])

  const expStreams = expandedCamera ? streams[expandedCamera.id] : undefined
  const expHasMain = Boolean(expStreams?.main_rtsp_url)
  const expHasSub = Boolean(expStreams?.sub_rtsp_url)
  const expCanSwitch = expHasMain && expHasSub
  const expMode: GridStream =
    expandedStream === 'sub' && expHasSub
      ? 'sub'
      : expandedStream === 'main' && expHasMain
        ? 'main'
        : expHasMain
          ? 'main'
          : 'sub'

  // Камера в статусе «recording» тоже онлайн: иначе на время записи ячейка
  // в сетке показывала бы «Офлайн» и не запускала плеер, хотя поток идёт
  // (согласовано с CameraDetailPage и CamerasPage).
  const isOnline = (c: Camera) => c.status === 'online' || c.status === 'recording'

  return (
    <div style={{ display: 'flex', flexDirection: 'column', height: 'calc(100vh - 32px)' }}>
      {/* Панель управления */}
      <div className="card" style={{ marginBottom: 12, padding: '10px 14px' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <LayoutGrid size={17} style={{ color: 'var(--accent)' }} />
            <span style={{ fontWeight: 600 }}>{t('gridPage.title')}</span>
          </div>

          {/* Размер сетки */}
          <div style={{ display: 'flex', gap: 4 }}>
            {GRID_SIZES.map((g, i) => (
              <button
                key={g.label}
                className={`btn btn-sm ${i === gridIndex ? 'btn-primary' : 'btn-outline'}`}
                onClick={() => {
                  setGridIndex(i)
                  setExpandedId(null)
                }}
                title={t('gridPage.sizeHint', { count: g.cols * g.rows })}
              >
                {g.label}
              </button>
            ))}
          </div>

          <div style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 12 }}>
            <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
              {t('gridPage.selectedLabel')} <strong style={{ color: 'var(--text-primary)' }}>{selected.length}</strong> {t('gridPage.ofTotal', { total: totalCells })}
            </span>
            {selected.length > 0 && (
              <button
                className="btn btn-outline btn-sm"
                onClick={() => { setSelected([]); setExpandedId(null) }}
              >
                <X size={13} /> {t('gridPage.clear')}
              </button>
            )}
          </div>
        </div>
      </div>

      {/* Основная область: сетка и панель выбора */}
      <div style={{ display: 'flex', gap: 12, flex: 1, minHeight: 0 }}>
        {/* Сетка */}
        <div style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
          {expandedCamera ? (
            /* Развёрнутый просмотр: одна камера на всю область, основной поток */
            <div style={{
              position: 'relative', flex: 1, background: '#000',
              borderRadius: 'var(--radius)', overflow: 'hidden', minHeight: 0,
            }}>
              <UnifiedCameraPlayer
                key={`exp-${expandedCamera.id}`}
                camera={expandedCamera}
                isOnline={isOnline(expandedCamera)}
                mseUrl={expMode === 'sub' ? streams[expandedCamera.id]?.sub_mse_url : streams[expandedCamera.id]?.mse_url}
                webrtcUrl={expMode === 'sub' ? streams[expandedCamera.id]?.sub_webrtc_url : streams[expandedCamera.id]?.webrtc_url}
                muted={false}
                showControls
                fillHeight
                onTransport={setExpandedTransport}
                liveChildren={
                  <>
                    {/* Рамки детекций: и MSE, и WebRTC дают задержку в доли
                        секунды, поправка на транспорт не нужна. */}
                    <DetectionOverlay
                      cameraId={expandedCamera.id}
                      enabled={(expandedCamera.osd?.enabled ?? true)
                        && (expandedCamera.osd?.show_boxes ?? true)}
                      lagSeconds={0}
                    />
                    {/* При развороте имя камеры стоит плашкой сверху, поэтому
                        OSD снизу показывает только время камеры (или сервера) и дату. */}
                    <LiveOsd position="bl" osd={expandedCamera.osd} timezone={expandedCamera.timezone} showName={false} />
                  </>
                }
              />
              <div style={{
                position: 'absolute', top: 8, left: 8, display: 'flex',
                alignItems: 'center', gap: 8, zIndex: 10,
              }}>
                <span style={{
                  background: 'rgba(0,0,0,0.65)', color: '#fff', padding: '3px 10px',
                  borderRadius: 4, fontSize: 13, fontWeight: 600,
                }}>
                  {expandedCamera.name}
                </span>
                {/* Текущий поток развёрнутого просмотра. Клик меняет его,
                    если у камеры есть оба; у одно-поточной камеры бейдж
                    неактивен, как и в сетке. */}
                <button
                  type="button"
                  disabled={!expCanSwitch}
                  onClick={(e) => {
                    e.stopPropagation()
                    if (!expCanSwitch) return
                    setExpandedStream(expMode === 'main' ? 'sub' : 'main')
                  }}
                  title={
                    expCanSwitch
                      ? expMode === 'main'
                        ? t('gridPage.switchToSub')
                        : t('gridPage.switchToMain')
                      : expHasSub
                        ? t('gridPage.noMainStream')
                        : t('gridPage.noSubStream')
                  }
                  style={{
                    background: expMode === 'sub'
                      ? 'rgba(255,255,255,0.22)'
                      : 'rgba(47,129,247,0.9)',
                    color: '#fff',
                    border: 'none',
                    padding: '3px 8px',
                    borderRadius: 4,
                    fontSize: 11,
                    fontWeight: 600,
                    cursor: expCanSwitch ? 'pointer' : 'default',
                    opacity: expCanSwitch ? 1 : 0.55,
                  }}
                >
                  {expMode === 'sub' ? 'SUB' : 'MAIN'}
                </button>
              </div>
              <button
                className="btn btn-sm"
                onClick={() => setExpandedId(null)}
                style={{
                  position: 'absolute', top: 8, right: 8, zIndex: 10,
                  background: 'rgba(0,0,0,0.65)', border: 'none', color: '#fff',
                }}
                title={t('gridPage.backToGrid')}
              >
                <Minimize2 size={14} /> {t('gridPage.collapse')}
              </button>
            </div>
          ) : (
            /* Сетка ячеек */
            <div
              style={{
                flex: 1,
                display: 'grid',
                gap: 8,
                gridTemplateColumns: `repeat(${grid.cols}, minmax(0, 1fr))`,
                gridTemplateRows: `repeat(${grid.rows}, 1fr)`,
                minHeight: 0,
              }}
            >
              {cells.map((cell, idx) => {
                const camera = cell.cameraId
                  ? cameras.find((c) => c.id === cell.cameraId)
                  : null

                // Камера уже получила разрешение на запуск.
                const canPlay = camera && readyIds.has(camera.id) && isOnline(camera)

                if (!camera) {
                  return (
                    <div
                      key={`empty-${idx}`}
                      style={{
                        background: 'rgba(255,255,255,0.02)',
                        border: '1px dashed var(--border)',
                        borderRadius: 'var(--radius)',
                        display: 'flex', alignItems: 'center', justifyContent: 'center',
                        minHeight: 0,
                      }}
                    >
                      <span style={{ color: 'var(--text-secondary)', fontSize: 12 }}>
                        {idx + 1}
                      </span>
                    </div>
                  )
                }

                // Доп. поток есть только если у камеры задан sub-URL. Иначе
                // go2rtc не регистрирует путь <id>_sub, и запрос к нему
                // возвращает 404 «stream not found» — играем основной поток.
                const hasSub = Boolean(streams[camera.id]?.sub_rtsp_url)
                // Основного может не быть: у камеры бывает только доп. поток.
                const hasMain = Boolean(streams[camera.id]?.main_rtsp_url)
                // По умолчанию — доп. поток (легче). Оператор может вернуть
                // этой камере основной; выбор хранится в localStorage.
                // Если основного нет — выбор игнорируется, играем доп.
                const wanted: GridStream = quality[camera.id] === 'main' ? 'main' : 'sub'
                const streamMode: GridStream =
                  wanted === 'main' && hasMain ? 'main' : hasSub ? 'sub' : 'main'
                // Переключать есть что только когда у камеры оба потока.
                const canSwitch = hasSub && hasMain

                return (
                  <div
                    key={camera.id}
                    onDoubleClick={() => setExpandedId(camera.id)}
                    title={t('gridPage.expandHint')}
                    style={{
                      position: 'relative', background: '#000',
                      borderRadius: 'var(--radius)', overflow: 'hidden', minHeight: 0,
                    }}
                  >
                    {canPlay ? (
                      /*
                       * В ячейке играет ДОПОЛНИТЕЛЬНЫЙ поток, если он есть.
                       *
                       * Он легче: меньше разрешение и битрейт. На 16-25
                       * ячейках это принципиально — основной поток в
                       * каждой из них положил бы и сеть, и машину.
                       * У камеры без доп. потока играем основной: путь
                       * <id>_sub в go2rtc не существует, и запрос к нему
                       * вернул бы 404 вместо картинки.
                       */
                      <LivePlayer
                        key={`${camera.id}-${streamMode}`}
                        mseUrl={streamMode === 'sub' ? streams[camera.id]?.sub_mse_url : streams[camera.id]?.mse_url}
                        // WebRTC — запасной путь: если MSE в ячейке не поднялся,
                        // плеер перейдёт на него (или наоборот — порядок задаёт preferMse).
                        webrtcUrl={streamMode === 'sub' ? streams[camera.id]?.sub_webrtc_url : streams[camera.id]?.webrtc_url}
                        // В сетке WebRTC не первым (preferMse): десятки
                        // соединений с ICE/DTLS перегрузят канал, а в мелкой
                        // ячейке разницы в задержке не видно.
                        preferMse
                        muted
                        showControls={false}
                      >
                        {/* Время камеры (или сервера) в углу ячейки. Имя камеры уже
                            показано полосой снизу, поэтому здесь только
                            метка времени — иначе она дублировалась бы. */}
                        <LiveOsd compact osd={camera.osd} timezone={camera.timezone} showName={false} />
                      </LivePlayer>
                    ) : (
                      <div style={{
                        position: 'absolute', inset: 0, display: 'flex',
                        alignItems: 'center', justifyContent: 'center',
                        color: 'var(--text-secondary)', fontSize: 12, gap: 6,
                      }}>
                        {isOnline(camera) ? (
                          <><Loader2 size={14} className="spin" /> {t('gridPage.starting')}</>
                        ) : (
                          t('gridPage.offline')
                        )}
                      </div>
                    )}

                    {/* Имя камеры */}
                    <div style={{
                      position: 'absolute', bottom: 0, left: 0, right: 0,
                      background: 'linear-gradient(transparent, rgba(0,0,0,0.75))',
                      padding: '12px 8px 5px',
                      display: 'flex', alignItems: 'center', gap: 6,
                      pointerEvents: 'none',
                    }}>
                      <span style={{
                        color: '#fff', fontSize: 11, fontWeight: 600,
                        overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                      }}>
                        {camera.name}
                      </span>
                      {/* Переключатель качества: MAIN/SUB по текущему потоку.
                          Клик меняет поток этой камеры; если у камеры только
                          один поток, кнопка неактивна и объясняет почему. */}
                      <button
                        type="button"
                        disabled={!canSwitch}
                        onClick={(e) => {
                          e.stopPropagation()
                          if (!canSwitch || !camera) return
                          setQuality((q) => ({
                            ...q,
                            [camera.id]: streamMode === 'sub' ? 'main' : 'sub',
                          }))
                        }}
                        onDoubleClick={(e) => e.stopPropagation()}
                        title={
                          canSwitch
                            ? streamMode === 'sub'
                              ? t('gridPage.switchToMain')
                              : t('gridPage.switchToSub')
                            : hasSub
                              ? t('gridPage.noMainStream')
                              : t('gridPage.noSubStream')
                        }
                        style={{
                          background: streamMode === 'sub'
                            ? 'rgba(255,255,255,0.18)'
                            : 'rgba(47,129,247,0.9)',
                          color: '#fff',
                          border: 'none',
                          padding: '1px 5px',
                          borderRadius: 3,
                          fontSize: 9,
                          fontWeight: 700,
                          letterSpacing: 0.4,
                          flexShrink: 0,
                          pointerEvents: 'auto',
                          cursor: canSwitch ? 'pointer' : 'default',
                          opacity: canSwitch ? 1 : 0.55,
                        }}
                      >
                        {streamMode === 'sub' ? 'SUB' : 'MAIN'}
                      </button>
                    </div>

                    {/* Кнопка разворота */}
                    <button
                      onClick={() => setExpandedId(camera.id)}
                      title={t('gridPage.expandFullHint')}
                      style={{
                        position: 'absolute', top: 6, right: 6,
                        // Выше видео и его наложений: иначе кнопка
                        // оказывается под ними и щелчок до неё не доходит.
                        zIndex: 20,
                        background: 'rgba(0,0,0,0.6)', border: 'none',
                        color: '#fff', borderRadius: 4, padding: '4px 6px',
                        cursor: 'pointer', display: 'flex', alignItems: 'center',
                      }}
                    >
                      <Maximize2 size={13} />
                    </button>
                  </div>
                )
              })}
            </div>
          )}
        </div>

        {/* Панель выбора камер */}
        <div style={{
          width: 260, flexShrink: 0, display: 'flex', flexDirection: 'column',
          background: 'var(--card-bg, #131a22)', borderRadius: 'var(--radius)',
          border: '1px solid var(--border)', overflow: 'hidden',
        }}>
          <div style={{
            padding: '10px 12px', borderBottom: '1px solid var(--border)',
            fontWeight: 600, fontSize: 13,
          }}>
            {t('gridPage.camerasTitle')}
          </div>

          <div style={{ flex: 1, overflowY: 'auto', padding: 6 }}>
            {loading ? (
              <div style={{ padding: 12, color: 'var(--text-secondary)', fontSize: 13 }}>
                {t('gridPage.loading')}
              </div>
            ) : loadError ? (
              <div style={{ padding: 12, display: 'flex', flexDirection: 'column', gap: 8, alignItems: 'flex-start' }}>
                <div style={{ color: 'var(--danger-text)', fontSize: 13 }}>
                  {t('gridPage.loadFailed')}
                </div>
                <button
                  className="btn btn-outline btn-sm"
                  onClick={() => setReloadKey((k) => k + 1)}
                >
                  <RefreshCw size={13} /> {t('common.retry')}
                </button>
              </div>
            ) : cameras.length === 0 ? (
              <div style={{ padding: 12, color: 'var(--text-secondary)', fontSize: 13 }}>
                {t('gridPage.noCameras')}
              </div>
            ) : (
              cameras.map((camera) => {
                const checked = selected.includes(camera.id)
                const online = isOnline(camera)

                return (
                  <button
                    key={camera.id}
                    onClick={() => toggleCamera(camera.id)}
                    style={{
                      display: 'flex', alignItems: 'center', gap: 8,
                      width: '100%', padding: '7px 8px', marginBottom: 2,
                      background: checked ? 'rgba(47,129,247,0.14)' : 'transparent',
                      border: 'none', borderRadius: 4, cursor: 'pointer',
                      textAlign: 'left', color: 'inherit',
                    }}
                    title={online ? t('gridPage.addToGrid') : t('gridPage.cameraOffline')}
                  >
                    {/* Галочка выбора */}
                    <span style={{
                      width: 16, height: 16, flexShrink: 0,
                      borderRadius: 3,
                      border: checked ? 'none' : '1px solid var(--border)',
                      background: checked ? 'var(--accent)' : 'transparent',
                      display: 'flex', alignItems: 'center', justifyContent: 'center',
                    }}>
                      {checked && <Check size={12} color="#fff" strokeWidth={3} />}
                    </span>

                    {/* Точка состояния */}
                    <span style={{
                      width: 7, height: 7, borderRadius: '50%', flexShrink: 0,
                      background: online ? 'var(--success)' : 'var(--text-secondary)',
                    }} />

                    <span style={{
                      fontSize: 12, overflow: 'hidden',
                      textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                      flex: 1,
                    }}>
                      {camera.name}
                    </span>

                    {/* Номер в порядке показа: оператор видит, какая
                        камера попадёт в первую ячейку */}
                    {checked && (
                      <span style={{
                        fontSize: 10, color: 'var(--accent)',
                        fontWeight: 700, flexShrink: 0,
                      }}>
                        {selected.indexOf(camera.id) + 1}
                      </span>
                    )}
                  </button>
                )
              })
            )}
          </div>

          {selected.length >= MAX_TILES && (
            <div style={{
              padding: '8px 12px', borderTop: '1px solid var(--border)',
              fontSize: 11, color: 'var(--warning)',
            }}>
              {t('gridPage.limitReached', { max: MAX_TILES })}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
