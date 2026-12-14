import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertTriangle, ArrowDownLeft, ArrowUpRight, Footprints, RefreshCw } from 'lucide-react'

import { camerasAPI, visitorsAPI, type Camera, type VisitorSeries, type VisitorSummary } from '../api/client'

/**
 * Периоды, за которые считается поток.
 *
 * Часы, а не дата: счётчик нужен для быстрых вопросов — «сколько прошло за
 * смену», «сколько за сутки», «сколько за неделю». Дату выбирают, когда
 * разбирают конкретный день, а это уже журнал событий.
 */
const PERIODS: { hours: number; key: string }[] = [
  { hours: 1, key: 'visitorsPage.periodHour' },
  { hours: 8, key: 'visitorsPage.periodShift' },
  { hours: 24, key: 'visitorsPage.periodDay' },
  { hours: 24 * 7, key: 'visitorsPage.periodWeek' },
]

/**
 * Подпись интервала на оси графика.
 *
 * Для суток и меньше — часы, для недели — даты: на недельном графике
 * подпись «14:00» повторялась бы семь раз и не говорила ничего.
 */
function bucketLabel(at: string, group: 'hour' | 'day'): string {
  const d = new Date(at)
  if (Number.isNaN(d.getTime())) return ''
  if (group === 'day') {
    return `${String(d.getDate()).padStart(2, '0')}.${String(d.getMonth() + 1).padStart(2, '0')}`
  }
  return `${String(d.getHours()).padStart(2, '0')}:00`
}

/** Столбик графика: вход вверх, выход вниз от общей оси. */
function VisitorBars({ series }: { series: VisitorSeries }) {
  const max = useMemo(() => {
    const m = Math.max(1, ...series.points.map((p) => Math.max(p.entered, p.exited)))
    return m
  }, [series.points])

  if (series.points.length === 0) {
    return null
  }

  return (
    <div style={{ display: 'flex', alignItems: 'flex-end', gap: 2, height: 180, marginTop: 12 }}>
      {series.points.map((p) => (
        <div
          key={p.at}
          // Подсказка с обеими цифрами: по высоте столбика видно соотношение,
          // а точные числа нужны при разборе смены.
          title={`${bucketLabel(p.at, series.group)} — ${p.entered} / ${p.exited}`}
          style={{ flex: 1, height: '100%', display: 'flex', flexDirection: 'column', justifyContent: 'flex-end' }}
        >
          <div
            style={{
              height: `${(p.entered / max) * 46}%`,
              background: 'var(--success, #34c759)',
              borderRadius: 2,
              minHeight: p.entered > 0 ? 2 : 0,
            }}
          />
          {/* Полоса-разделитель делает заметной нулевую линию: без неё
              столбики «выхода» висели бы в воздухе. */}
          <div style={{ height: 1, background: 'var(--border, #30363d)' }} />
          <div
            style={{
              height: `${(p.exited / max) * 46}%`,
              background: 'var(--warning, #ff9f0a)',
              borderRadius: 2,
              minHeight: p.exited > 0 ? 2 : 0,
            }}
          />
          <div
            style={{
              height: 16,
              fontSize: 10,
              textAlign: 'center',
              color: 'var(--text-secondary)',
              whiteSpace: 'nowrap',
              overflow: 'hidden',
            }}
          >
            {series.points.length <= 32 || new Date(p.at).getHours() % 3 === 0
              ? bucketLabel(p.at, series.group)
              : ''}
          </div>
        </div>
      ))}
    </div>
  )
}

export default function VisitorsPage() {
  const { t } = useTranslation()
  const [hours, setHours] = useState(24)
  const [cameraId, setCameraId] = useState('')
  const [countCars, setCountCars] = useState(false)
  const [cameras, setCameras] = useState<Camera[]>([])
  const [series, setSeries] = useState<VisitorSeries | null>(null)
  const [summary, setSummary] = useState<VisitorSummary | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  useEffect(() => {
    camerasAPI.list()
      .then((res) => setCameras(res.data || []))
      .catch(() => {
        /* Список камер нужен только для фильтра: без него страница работает. */
      })
  }, [])

  const load = useCallback(() => {
    setLoading(true)
    setError('')
    const cls = countCars ? 'all' : 'person'
    // Серия нужна для графика (по одной камере, если выбрана), сводка — для
    // таблицы. Два запроса параллельно: каждый считается на сервере, и
    // складывать их в один ответ пришлось бы только ради экономии вызова.
    Promise.all([
      visitorsAPI.series({ hours, cameraId: cameraId || undefined, class: cls }),
      visitorsAPI.summary({ hours, class: cls }),
    ])
      .then(([s, sum]) => {
        setSeries(s.data)
        setSummary(sum.data)
      })
      .catch((e) => {
        setError(e?.response?.data?.error || t('visitorsPage.loadFailed'))
      })
      .finally(() => setLoading(false))
  }, [hours, cameraId, countCars, t])

  useEffect(() => { load() }, [load])

  // Камеры без линии показываем отдельной строкой-пояснением: ноль у них
  // означает не «никто не проходил», а «считать нечего».
  const withoutLine = (summary?.cameras ?? []).filter((c) => !c.enabled_line)

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('visitorsPage.title')}</h1>
          <p>{t('visitorsPage.subtitle')}</p>
        </div>
        <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
          <select className="input" value={hours} onChange={(e) => setHours(Number(e.target.value))} style={{ width: 150 }}>
            {PERIODS.map((p) => (
              <option key={p.hours + p.key} value={p.hours}>{t(p.key)}</option>
            ))}
          </select>
          <select className="input" value={cameraId} onChange={(e) => setCameraId(e.target.value)} style={{ width: 200 }}>
            <option value="">{t('visitorsPage.allCameras')}</option>
            {cameras.map((c) => (
              <option key={c.id} value={c.id}>{c.name}</option>
            ))}
          </select>
          <button className="btn btn-outline btn-sm" onClick={load} disabled={loading}>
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

      <div className="grid" style={{ gridTemplateColumns: 'repeat(auto-fit, minmax(180px, 1fr))', marginBottom: 20 }}>
        <div className="stat-card">
          <div className="stat-label">{t('visitorsPage.entered')}</div>
          <div className="stat-value" style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <ArrowDownLeft size={20} style={{ color: 'var(--success, #34c759)' }} />
            {series?.entered ?? 0}
          </div>
          <div className="stat-label">{t('visitorsPage.forPeriod')}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">{t('visitorsPage.exited')}</div>
          <div className="stat-value" style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <ArrowUpRight size={20} style={{ color: 'var(--warning, #ff9f0a)' }} />
            {series?.exited ?? 0}
          </div>
          <div className="stat-label">{t('visitorsPage.forPeriod')}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">{t('visitorsPage.diff')}</div>
          <div className="stat-value">
            {(series?.entered ?? 0) - (series?.exited ?? 0)}
          </div>
          <div className="stat-label">{t('visitorsPage.diffHint')}</div>
        </div>
      </div>

      <div className="card" style={{ marginBottom: 20 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
          <h2 style={{ fontSize: 16, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Footprints size={16} />
            {t('visitorsPage.chartTitle')}
          </h2>
          <label style={{ fontSize: 12, color: 'var(--text-secondary)', display: 'flex', alignItems: 'center', gap: 6 }}>
            <input type="checkbox" checked={countCars} onChange={(e) => setCountCars(e.target.checked)} />
            {t('visitorsPage.includeVehicles')}
          </label>
        </div>

        {series && series.points.length > 0 ? (
          <>
            <VisitorBars series={series} />
            <div style={{ marginTop: 8, display: 'flex', gap: 14, fontSize: 12 }}>
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                <span style={{ width: 10, height: 10, borderRadius: 2, background: 'var(--success, #34c759)' }} />
                {t('visitorsPage.entered')}
              </span>
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                <span style={{ width: 10, height: 10, borderRadius: 2, background: 'var(--warning, #ff9f0a)' }} />
                {t('visitorsPage.exited')}
              </span>
            </div>
          </>
        ) : (
          <p style={{ color: 'var(--text-secondary)', marginBottom: 0 }}>
            {loading ? t('common.loading') : t('visitorsPage.noData')}
          </p>
        )}
      </div>

      <div className="card">
        <h2 style={{ fontSize: 16, marginTop: 0 }}>{t('visitorsPage.byCamera')}</h2>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>{t('eventsPage.thCamera')}</th>
                <th>{t('visitorsPage.entered')}</th>
                <th>{t('visitorsPage.exited')}</th>
                <th>{t('visitorsPage.lineState')}</th>
                <th>{t('visitorsPage.mode')}</th>
              </tr>
            </thead>
            <tbody>
              {(summary?.cameras ?? []).map((c) => (
                <tr key={c.camera_id}>
                  <td>
                    <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
                      <span
                        className={`badge-dot ${c.status === 'online' ? 'badge-dot-online' : 'badge-dot-offline'}`}
                        title={c.status || 'unknown'}
                      />
                      {c.camera_name || c.camera_id.slice(0, 8)}
                      {!c.enabled && (
                        <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                          ({t('visitorsPage.disabled')})
                        </span>
                      )}
                    </span>
                  </td>
                  <td>{c.entered}</td>
                  <td>{c.exited}</td>
                  <td style={{ color: c.enabled_line ? undefined : 'var(--text-secondary)' }}>
                    {c.enabled_line ? t('visitorsPage.lineOn') : t('visitorsPage.lineOff')}
                  </td>
                  {/* Режим линии: ноль в колонке «выход» у камеры с «только
                      вход» — это настройка, а не отсутствие людей. */}
                  <td style={{ color: 'var(--text-secondary)' }}>
                    {c.enabled_line
                      ? t(`visitorsPage.mode_${c.line_direction || 'both'}`)
                      : '—'}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {withoutLine.length > 0 && (
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 0 }}>
            {t('visitorsPage.lineOffHint', { count: withoutLine.length })}
          </p>
        )}
      </div>
    </div>
  )
}
