import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertTriangle, Flame, RefreshCw } from 'lucide-react'

import { camerasAPI, heatmapAPI, type Camera, type HeatmapData } from '../api/client'
import { authToken } from '../host/hostBridge'

/**
 * Периоды, за которые строится карта.
 *
 * Неделя и месяц — рабочие для «горячих зон»: по одному дню нельзя отличить
 * место, где люди бывают всегда, от случайной толпы на мероприятии.
 */
const PERIODS: { hours: number; key: string }[] = [
  { hours: 1, key: 'heatmapPage.periodHour' },
  { hours: 24, key: 'heatmapPage.periodDay' },
  { hours: 24 * 7, key: 'heatmapPage.periodWeek' },
  { hours: 24 * 30, key: 'heatmapPage.periodMonth' },
]

/**
 * Цвет клетки по её доле от максимума.
 *
 * Берём оттенок: жёлтый у редко посещаемых, красный — у самых горячих, и
 * прозрачность растёт вместе с долей. Одно только значение без цвета на
 * картинке камеры не читалось бы.
 */
function cellStyle(value: number, max: number): { fill: string } {
  const ratio = max > 0 ? value / max : 0
  // От жёлтого (55°) к красному (0°): чем больше попаданий, тем «горячее».
  const hue = Math.round(55 * (1 - ratio))
  // Прозрачность: минимум 0.15, иначе редкие клетки теряются на фоне.
  const alpha = 0.15 + 0.65 * ratio
  return { fill: `hsla(${hue}, 95%, 50%, ${alpha.toFixed(3)})` }
}

export default function HeatmapPage() {
  const { t } = useTranslation()
  const [cameras, setCameras] = useState<Camera[]>([])
  const [cameraId, setCameraId] = useState('')
  const [hours, setHours] = useState(24)
  const [data, setData] = useState<HeatmapData | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    camerasAPI.list()
      .then((res) => {
        const list = res.data || []
        setCameras(list)
        if (list.length > 0 && !cameraId) setCameraId(list[0].id)
      })
      .catch(() => {
        /* Без списка камер страница бесполезна, но ошибку покажет загрузка карты. */
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const load = useCallback(() => {
    if (!cameraId) return
    setLoading(true)
    setError('')
    heatmapAPI.get(cameraId, hours)
      .then((res) => setData(res.data))
      .catch((e) => setError(e?.response?.data?.error || t('heatmapPage.loadFailed')))
      .finally(() => setLoading(false))
  }, [cameraId, hours, t])

  useEffect(() => { load() }, [load])

  // Кадр для фона. Субпоток — тот же, который анализирует детектор, поэтому
  // клетки попадают на место; у камер парка пропорции основного и субпотока
  // разные, и по основному карта съехала бы.
  const snapshotUrl = useMemo(() => {
    if (!cameraId) return ''
    const token = authToken()
    return `/api/v1/cameras/${cameraId}/snapshot${token ? `?jwt=${encodeURIComponent(token)}` : ''}&stream=sub`
  }, [cameraId])

  const hasData = !!data && data.cells.length > 0

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('heatmapPage.title')}</h1>
          <p>{t('heatmapPage.subtitle')}</p>
        </div>
        <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
          <select
            className="input"
            value={cameraId}
            onChange={(e) => setCameraId(e.target.value)}
            style={{ width: 220 }}
          >
            <option value="">{t('heatmapPage.selectCamera')}</option>
            {cameras.map((c) => (
              <option key={c.id} value={c.id}>{c.name}</option>
            ))}
          </select>
          <select
            className="input"
            value={hours}
            onChange={(e) => setHours(Number(e.target.value))}
            style={{ width: 150 }}
          >
            {PERIODS.map((p) => (
              <option key={p.hours} value={p.hours}>{t(p.key)}</option>
            ))}
          </select>
          <button className="btn btn-outline btn-sm" onClick={load} disabled={loading || !cameraId}>
            <RefreshCw size={14} style={{ marginRight: 6 }} />
            {t('common.refresh')}
          </button>
        </div>
      </div>

      {error && (
        <div className="card" style={{ marginBottom: 16, color: 'var(--danger-text)' }}>
          <AlertTriangle size={16} style={{ marginRight: 8, verticalAlign: 'middle' }} />
          {error}
        </div>
      )}

      <div className="card">
        {!hasData ? (
          <p style={{ color: 'var(--text-secondary)', margin: 0 }}>
            {loading ? t('common.loading') : t('heatmapPage.noData')}
          </p>
        ) : (
          <>
            <div style={{ position: 'relative', borderRadius: 8, overflow: 'hidden', border: '1px solid var(--border)', lineHeight: 0 }}>
              <img
                src={snapshotUrl}
                alt={t('heatmapPage.frameAlt')}
                style={{ width: '100%', display: 'block', userSelect: 'none' }}
                draggable={false}
              />
              <svg
                viewBox={`0 0 ${data!.grid_w} ${data!.grid_h}`}
                preserveAspectRatio="none"
                style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }}
              >
                {data!.cells.map((c) => (
                  <rect
                    key={`${c.x}:${c.y}`}
                    x={c.x}
                    y={c.y}
                    width={1}
                    height={1}
                    style={cellStyle(c.hits, data!.max)}
                  />
                ))}
              </svg>
            </div>

            <div style={{ display: 'flex', alignItems: 'center', gap: 14, marginTop: 12, flexWrap: 'wrap', fontSize: 12 }}>
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                <Flame size={14} style={{ color: 'var(--danger, #ff453a)' }} />
                {t('heatmapPage.legendMax', { max: data!.max })}
              </span>
              <span style={{ color: 'var(--text-secondary)' }}>
                {t('heatmapPage.legendTotal', { total: data!.total })}
              </span>
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6, color: 'var(--text-secondary)' }}>
                <span style={{ width: 12, height: 12, borderRadius: 2, background: 'hsla(55, 95%, 50%, 0.35)' }} />
                {t('heatmapPage.legendCold')}
                <span style={{ width: 12, height: 12, borderRadius: 2, background: 'hsla(0, 95%, 50%, 0.8)' }} />
                {t('heatmapPage.legendHot')}
              </span>
            </div>
            <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 0 }}>
              {t('heatmapPage.hint')}
            </p>
          </>
        )}
      </div>
    </div>
  )
}
