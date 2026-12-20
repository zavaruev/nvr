import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Pause, Play, RotateCcw, RotateCw, Volume2, VolumeX } from 'lucide-react'
import {
  eventsAPI,
  recordingsAPI,
  type Camera,
  type DetectionEvent,
  type TimelineDetectionMark,
  type TimelineItem,
} from '../api/client'
import { useToast } from '../context/ToastContext'
import { useServerClock } from '../hooks/useServerClock'
import {
  formatClockInZone,
  todayIsoInZone,
  zoneOffsetSecondsAt,
} from '../utils/cameraTimezone'
import ArchiveDetectionOverlay from './ArchiveDetectionOverlay'
import CanvasTimeline from './CanvasTimeline'
import LivePlayer from './LivePlayer'

export interface UnifiedCameraPlayerProps {
  camera: Camera
  /** Живые адреса потоков (включая sub, выбранный родителем). */
  mseUrl?: string
  webrtcUrl?: string
  isOnline?: boolean
  muted?: boolean
  volume?: number
  showControls?: boolean
  /** Растягивать видеообласть по высоте родителя (нужно в развороте сетки). */
  fillHeight?: boolean
  onTransport?: (transport: 'webrtc' | 'mse' | null) => void
  /** Наложения поверх живого видео (DetectionOverlay, LiveOsd). */
  liveChildren?: React.ReactNode
  /** Заглушка для офлайн-камеры в режиме LIVE (позволяет всё равно смотреть архив). */
  offlinePlaceholder?: React.ReactNode
}

interface PreparedChunk {
  id: string
  filePath: string
  startTime: string
  endTime: string
  startMs: number
  endMs: number
}

const SPEEDS = [0.5, 1, 1.5, 2]
const TIMELINE_REFRESH_MS = 60_000

/**
 * Единый плеер камеры: живой эфир (WebRTC/MSE) + архивные MP4-фрагменты + шкала.
 *
 * Зачем обёртка над LivePlayer вместо переделки самого LivePlayer:
 * в сетке из 16–36 плиток каждая ячейка должна оставаться максимально лёгкой,
 * а на карточке камеры и в развёрнутом просмотре оператор может переключиться
 * с живого эфира в прошлое прямо по шкале и вернуться обратно в LIVE одним кликом.
 */
export default function UnifiedCameraPlayer({
  camera,
  mseUrl,
  webrtcUrl,
  isOnline = true,
  muted = true,
  volume = 0.7,
  showControls = false,
  fillHeight = false,
  onTransport,
  liveChildren,
  offlinePlaceholder,
}: UnifiedCameraPlayerProps) {
  const { t } = useTranslation()
  const toast = useToast()
  const { timezone: serverTimezone, offsetSeconds: serverOffsetSec } = useServerClock()

  const [timelineZone, setTimelineZone] = useState<{
    date: string
    timezone?: string
    tzOffsetSec?: number
    dayStartMs?: number
    dayEndMs?: number
  } | null>(null)

  const effectiveTz =
    camera.timezone ||
    timelineZone?.timezone ||
    (serverTimezone && serverTimezone !== 'Local' ? serverTimezone : undefined)

  const effectiveOffsetSec = camera.timezone
    ? (timelineZone?.timezone === camera.timezone && timelineZone.tzOffsetSec !== undefined
        ? timelineZone.tzOffsetSec
        : zoneOffsetSecondsAt(Date.now(), camera.timezone) ?? undefined)
    : timelineZone?.tzOffsetSec !== undefined
      ? timelineZone.tzOffsetSec
      : serverTimezone || serverOffsetSec !== 0
        ? serverOffsetSec
        : undefined

  const effectiveToday = todayIsoInZone(effectiveTz, effectiveOffsetSec)

  const [mode, setMode] = useState<'live' | 'archive'>('live')
  const [selectedDate, setSelectedDate] = useState<string>(() => effectiveToday)
  const manualDateSelectedRef = useRef(false)
  const [items, setItems] = useState<TimelineItem[]>([])
  const [detections, setDetections] = useState<TimelineDetectionMark[]>([])
  const [loadingTimeline, setLoadingTimeline] = useState(false)

  const [activeChunkIndex, setActiveChunkIndex] = useState<number | null>(null)
  const [playheadMs, setPlayheadMs] = useState<number>(() => Date.now())
  const [seekEpoch, setSeekEpoch] = useState(0)
  const pendingOffsetSecRef = useRef(0)

  const archiveVideoRef = useRef<HTMLVideoElement | null>(null)
  const [archivePlaying, setArchivePlaying] = useState(true)
  const [archiveMuted, setArchiveMuted] = useState(muted)
  const [speed, setSpeed] = useState(1)
  const [archiveEvents, setArchiveEvents] = useState<DetectionEvent[]>([])

  // При смене камеры сбрасываем просмотр в текущий живой эфир, чтобы не
  // остаться на архивном фрагменте предыдущей камеры.
  useEffect(() => {
    manualDateSelectedRef.current = false
    setMode('live')
    setActiveChunkIndex(null)
    setTimelineZone(null)
    setSelectedDate(todayIsoInZone(camera.timezone || undefined, effectiveOffsetSec))
    setPlayheadMs(Date.now())
    setArchiveEvents([])
  }, [camera.id, camera.timezone])

  // Когда приходит часовой пояс сервера или камеры и оператор в LIVE (не выбирал
  // прошлый день вручную), переводим дату шкалы на «сегодня в поясе камеры».
  useEffect(() => {
    if (mode !== 'live' || manualDateSelectedRef.current) return
    if (selectedDate !== effectiveToday) {
      setSelectedDate(effectiveToday)
    }
  }, [effectiveToday, mode, selectedDate])

  // Загружаем раскладку дня и корзины движения/детекций с шагом 15 с.
  const loadTimeline = useCallback(async (background = false) => {
    if (!background) setLoadingTimeline(true)
    try {
      const res = await recordingsAPI.timeline({
        date: selectedDate,
        camera_id: camera.id,
        tz: camera.timezone || undefined,
        bucket_sec: 15,
      })
      setItems(res.data.items || [])
      setDetections(res.data.detections || [])
      setTimelineZone({
        date: res.data.date || selectedDate,
        timezone: res.data.timezone || undefined,
        tzOffsetSec: res.data.tz_offset_sec,
        dayStartMs: res.data.day_start_ms,
        dayEndMs: res.data.day_end_ms,
      })
    } catch {
      if (!background) {
        setItems([])
        setDetections([])
      }
    } finally {
      if (!background) setLoadingTimeline(false)
    }
  }, [camera.id, camera.timezone, selectedDate])

  useEffect(() => {
    void loadTimeline(false)
  }, [loadTimeline])

  // Для сегодняшних суток обновляем шкалу раз в минуту, чтобы новые закрытые
  // 5-минутные файлы и свежие метки движения появлялись без перезагрузки страницы.
  useEffect(() => {
    if (selectedDate !== effectiveToday) return
    const timer = setInterval(() => {
      void loadTimeline(true)
    }, TIMELINE_REFRESH_MS)
    return () => clearInterval(timer)
  }, [effectiveToday, loadTimeline, selectedDate])

  // В режиме LIVE двигаем иглу текущего времени раз в секунду.
  useEffect(() => {
    if (mode !== 'live') return
    setPlayheadMs(Date.now())
    const timer = setInterval(() => {
      setPlayheadMs(Date.now())
    }, 1000)
    return () => clearInterval(timer)
  }, [mode])

  const sortedChunks = useMemo<PreparedChunk[]>(() => {
    return items
      .filter((it) => Boolean(it.file_path))
      .map((it) => ({
        id: it.id,
        filePath: it.file_path || '',
        startTime: it.start_time,
        endTime: it.end_time,
        startMs: new Date(it.start_time).getTime(),
        endMs: new Date(it.end_time).getTime(),
      }))
      .filter((c) => Number.isFinite(c.startMs) && Number.isFinite(c.endMs) && c.endMs > c.startMs)
      .sort((a, b) => a.startMs - b.startMs)
  }, [items])

  const activeChunk =
    activeChunkIndex !== null && activeChunkIndex >= 0 && activeChunkIndex < sortedChunks.length
      ? sortedChunks[activeChunkIndex]
      : null

  // Следующий подряд фрагмент предзагружаем заранее, чтобы при переходе между
  // 5-минутными файлами браузер не тратил секунду на открытие нового соединения.
  const nextPreloadUrl = useMemo(() => {
    if (mode !== 'archive' || activeChunkIndex === null || !activeChunk) return null
    const next = sortedChunks[activeChunkIndex + 1]
    if (!next || next.startMs - activeChunk.endMs > 10_000) return null
    return recordingsAPI.fileUrl(next.filePath)
  }, [activeChunk, activeChunkIndex, mode, sortedChunks])

  const activeChunkUrl = useMemo(
    () => (activeChunk ? recordingsAPI.fileUrl(activeChunk.filePath) : ''),
    [activeChunk],
  )

  // Загружаем точные события (для рамок поверх архивного кадра) на период активного фрагмента.
  useEffect(() => {
    if (mode !== 'archive' || !activeChunk) {
      setArchiveEvents([])
      return
    }
    let alive = true
    eventsAPI
      .list({
        camera_id: camera.id,
        from: activeChunk.startTime,
        to: activeChunk.endTime,
        page_size: 200,
      })
      .then((res) => {
        if (alive) setArchiveEvents(res.data.events || [])
      })
      .catch(() => {
        if (alive) setArchiveEvents([])
      })
    return () => {
      alive = false
    }
  }, [activeChunk, camera.id, mode])

  // Применяем перемотку как при смене файла (после loadedmetadata), так и внутри
  // уже открытого 5-минутного файла (когда readyState >= 1).
  useEffect(() => {
    if (mode !== 'archive' || !activeChunk) return
    const v = archiveVideoRef.current
    if (!v) return
    const offset = pendingOffsetSecRef.current
    if (v.readyState >= 1) {
      const limit = Number.isFinite(v.duration) && v.duration > 0 ? v.duration : offset
      v.currentTime = Math.max(0, Math.min(offset, Math.max(0, limit - 0.25)))
      if (v.paused && archivePlaying) {
        void v.play().catch(() => setArchivePlaying(false))
      }
    }
  }, [activeChunk, archivePlaying, mode, seekEpoch])

  // Скорость и звук применяем к элементу напрямую, чтобы не сбрасывались между фрагментами.
  useEffect(() => {
    const v = archiveVideoRef.current
    if (!v) return
    v.playbackRate = speed
    v.muted = archiveMuted
    v.volume = volume
  }, [activeChunk?.id, archiveMuted, mode, speed, volume])

  const handleReturnLive = useCallback(() => {
    manualDateSelectedRef.current = false
    setMode('live')
    setActiveChunkIndex(null)
    setSelectedDate(effectiveToday)
    setPlayheadMs(Date.now())
  }, [effectiveToday])

  const handleDateChange = useCallback((nextDate: string) => {
    manualDateSelectedRef.current = nextDate !== effectiveToday
    setSelectedDate(nextDate)
  }, [effectiveToday])

  const handleSeek = useCallback((targetMs: number) => {
    if (selectedDate === effectiveToday && targetMs >= Date.now() - 3000) {
      handleReturnLive()
      return
    }
    if (sortedChunks.length === 0) {
      toast.info(t('timelinePlayer.noArchiveForDay'))
      return
    }

    // Если несколько фрагментов перекрываются по времени, берём самый свежий
    // (с наибольшим startMs <= targetMs), а в пустом разрыве — ближайший следующий.
    let chosenIdx = -1
    for (let i = 0; i < sortedChunks.length; i++) {
      const c = sortedChunks[i]
      if (c.startMs <= targetMs && targetMs < c.endMs) {
        chosenIdx = i
      }
    }

    let chosenStartTarget = targetMs
    let gapJump = false

    if (chosenIdx === -1) {
      const nextIdx = sortedChunks.findIndex((c) => c.startMs >= targetMs)
      chosenIdx = nextIdx >= 0 ? nextIdx : sortedChunks.length - 1
      chosenStartTarget = sortedChunks[chosenIdx].startMs
      gapJump = true
    }

    if (gapJump) {
      toast.info(t('timelinePlayer.noArchiveAtTime'))
    }

    const chunk = sortedChunks[chosenIdx]
    const offsetSec = Math.max(0, (chosenStartTarget - chunk.startMs) / 1000)
    pendingOffsetSecRef.current = offsetSec
    setActiveChunkIndex(chosenIdx)
    setMode('archive')
    setArchivePlaying(true)
    setPlayheadMs(chunk.startMs + offsetSec * 1000)
    setSeekEpoch((e) => e + 1)
  }, [effectiveToday, handleReturnLive, selectedDate, sortedChunks, t, toast])

  const handleArchiveEnded = useCallback(() => {
    if (activeChunkIndex === null || !activeChunk) return
    const nextIdx = activeChunkIndex + 1
    if (nextIdx < sortedChunks.length) {
      const next = sortedChunks[nextIdx]
      pendingOffsetSecRef.current = 0
      setActiveChunkIndex(nextIdx)
      setArchivePlaying(true)
      setPlayheadMs(next.startMs)
      setSeekEpoch((e) => e + 1)
      return
    }
    // Если последний фрагмент сегодняшнего дня доиграл до конца, плавно возвращаемся в LIVE.
    if (selectedDate === effectiveToday) {
      handleReturnLive()
    } else {
      setArchivePlaying(false)
    }
  }, [activeChunk, activeChunkIndex, effectiveToday, handleReturnLive, selectedDate, sortedChunks])

  const toggleArchivePlay = () => {
    const v = archiveVideoRef.current
    if (!v) return
    if (v.paused) {
      void v.play().then(() => setArchivePlaying(true)).catch(() => setArchivePlaying(false))
    } else {
      v.pause()
      setArchivePlaying(false)
    }
  }

  const seekRelative = (deltaSec: number) => {
    handleSeek(playheadMs + deltaSec * 1000)
  }

  const cycleSpeed = () => {
    setSpeed((prev) => {
      const idx = SPEEDS.indexOf(prev)
      return SPEEDS[(idx + 1) % SPEEDS.length]
    })
  }

  const showArchiveOverlayBoxes =
    (camera.osd?.enabled ?? true) && (camera.osd?.show_boxes ?? true)

  return (
    <div style={{
      display: 'flex',
      flexDirection: 'column',
      width: '100%',
      height: fillHeight ? '100%' : undefined,
      minHeight: fillHeight ? 0 : undefined,
      background: '#000',
    }}>
      {/* Область видео: либо LIVE через WebRTC/MSE, либо архивный MP4 */}
      <div style={{
        position: 'relative',
        flex: fillHeight ? 1 : undefined,
        minHeight: fillHeight ? 0 : undefined,
        width: '100%',
        background: '#000',
      }}>
        {mode === 'live' ? (
          isOnline ? (
            <LivePlayer
              className={fillHeight ? 'unified-live-fill' : ''}
              mseUrl={mseUrl}
              webrtcUrl={webrtcUrl}
              muted={muted}
              volume={volume}
              showControls={showControls}
              onTransport={onTransport}
            >
              {liveChildren}
            </LivePlayer>
          ) : (
            offlinePlaceholder || (
              <div className="video-placeholder" style={{ position: 'relative' }}>
                <p style={{ color: 'var(--text-secondary)' }}>{t('cameraPage.offline')}</p>
              </div>
            )
          )
        ) : (
          <div
            className={`video-player-wrapper ${fillHeight ? 'unified-live-fill' : ''}`}
            style={{ position: 'relative', overflow: 'hidden' }}
          >
            <video
              ref={archiveVideoRef}
              key={activeChunk?.id || 'archive-empty'}
              src={activeChunkUrl}
              autoPlay
              playsInline
              className="video-player"
              onClick={toggleArchivePlay}
              onPlay={() => setArchivePlaying(true)}
              onPause={() => setArchivePlaying(false)}
              onLoadedMetadata={(e) => {
                const offset = pendingOffsetSecRef.current
                const d = e.currentTarget.duration
                if (offset > 0) {
                  const limit = Number.isFinite(d) && d > 0 ? d : offset
                  e.currentTarget.currentTime = Math.min(offset, Math.max(0, limit - 0.25))
                }
                e.currentTarget.playbackRate = speed
                e.currentTarget.muted = archiveMuted
                e.currentTarget.volume = volume
              }}
              onTimeUpdate={(e) => {
                if (!activeChunk) return
                setPlayheadMs(activeChunk.startMs + e.currentTarget.currentTime * 1000)
              }}
              onEnded={handleArchiveEnded}
              onError={handleArchiveEnded}
              style={{
                width: '100%',
                height: '100%',
                objectFit: 'contain',
                background: '#000',
                cursor: 'pointer',
              }}
            />

            {/* Скрытая предзагрузка следующего 5-минутного фрагмента без мигания плеера */}
            {nextPreloadUrl && (
              <video
                key={`preload-${nextPreloadUrl}`}
                src={nextPreloadUrl}
                preload="auto"
                muted
                playsInline
                style={{ display: 'none' }}
              />
            )}

            {activeChunk && showArchiveOverlayBoxes && archiveEvents.length > 0 && (
              <ArchiveDetectionOverlay
                startTime={activeChunk.startTime}
                events={archiveEvents}
                videoRef={archiveVideoRef}
              />
            )}

            {/* Нижняя панель управления архивом (не пересекается с верхними кнопками GridPage) */}
            <div style={{
              position: 'absolute',
              left: 10,
              right: 10,
              bottom: 10,
              zIndex: 12,
              display: 'flex',
              alignItems: 'center',
              gap: 8,
              flexWrap: 'wrap',
              padding: '6px 10px',
              borderRadius: 8,
              background: 'rgba(13,17,23,0.82)',
              border: '1px solid rgba(255,255,255,0.14)',
              backdropFilter: 'blur(4px)',
              color: '#fff',
              fontSize: 12,
            }}>
              <span style={{
                display: 'inline-flex',
                alignItems: 'center',
                gap: 5,
                padding: '2px 7px',
                borderRadius: 4,
                background: 'rgba(255,69,58,0.22)',
                color: '#ff8a80',
                fontWeight: 700,
                fontSize: 11,
              }}>
                {t('timelinePlayer.archive')}
              </span>
              <span style={{ fontFamily: 'ui-monospace, monospace', fontWeight: 600 }}>
                {formatClockInZone(playheadMs, true, effectiveTz, effectiveOffsetSec)}
              </span>

              <div style={{ display: 'flex', alignItems: 'center', gap: 4, marginLeft: 4 }}>
                <button
                  type="button"
                  className="btn btn-outline btn-sm"
                  style={{ padding: '2px 6px' }}
                  onClick={() => seekRelative(-5)}
                  title={t('timelinePlayer.back5s')}
                >
                  <RotateCcw size={13} />
                </button>
                <button
                  type="button"
                  className="btn btn-outline btn-sm"
                  style={{ padding: '2px 8px' }}
                  onClick={toggleArchivePlay}
                  title={archivePlaying ? t('timelinePlayer.pause') : t('timelinePlayer.play')}
                >
                  {archivePlaying ? <Pause size={13} /> : <Play size={13} />}
                </button>
                <button
                  type="button"
                  className="btn btn-outline btn-sm"
                  style={{ padding: '2px 6px' }}
                  onClick={() => seekRelative(5)}
                  title={t('timelinePlayer.forward5s')}
                >
                  <RotateCw size={13} />
                </button>
                <button
                  type="button"
                  className="btn btn-outline btn-sm"
                  style={{ padding: '2px 7px', fontSize: 11, fontFamily: 'ui-monospace, monospace' }}
                  onClick={cycleSpeed}
                  title={t('timelinePlayer.speed')}
                >
                  {speed}×
                </button>
                <button
                  type="button"
                  className="btn btn-outline btn-sm"
                  style={{ padding: '2px 6px' }}
                  onClick={() => setArchiveMuted((m) => !m)}
                >
                  {archiveMuted ? <VolumeX size={13} /> : <Volume2 size={13} />}
                </button>
              </div>

              <button
                type="button"
                onClick={handleReturnLive}
                style={{
                  marginLeft: 'auto',
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 5,
                  padding: '3px 10px',
                  borderRadius: 5,
                  border: 'none',
                  background: '#238636',
                  color: '#fff',
                  fontWeight: 700,
                  fontSize: 11,
                  cursor: 'pointer',
                }}
              >
                {t('timelinePlayer.live')}
              </button>
            </div>
          </div>
        )}
      </div>

      {/* Интерактивная шкала архива и движения прямо под видео */}
      <CanvasTimeline
        date={selectedDate}
        onDateChange={handleDateChange}
        timeZone={effectiveTz}
        tzOffsetSec={effectiveOffsetSec}
        dayStartMsOverride={timelineZone?.date === selectedDate ? timelineZone.dayStartMs : undefined}
        dayEndMsOverride={timelineZone?.date === selectedDate ? timelineZone.dayEndMs : undefined}
        items={items}
        detections={detections}
        mode={mode}
        playheadMs={playheadMs}
        loading={loadingTimeline}
        onSeek={handleSeek}
        onLive={handleReturnLive}
      />
    </div>
  )
}
