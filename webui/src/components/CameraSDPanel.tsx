import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertCircle, Download, HardDrive, Loader2, RefreshCw, Save, Video } from 'lucide-react'
import {
  cameraSDAPI,
  type CameraSDClip, type CameraSDDay, type CameraSDStatus,
} from '../api/client'
import { authToken } from '../host/hostBridge'
import { useToast } from '../context/ToastContext'

/**
 * Раздел «SD-карта» карточки камеры: состояние карты, запись на неё и
 * просмотр записей с карты.
 *
 * Почему просмотр через наш сервер, а не ссылкой на камеру. Камера отдаёт
 * клип по своему HTTP с Basic-аутентификацией, и браузер показал бы
 * системное окно ввода логина, а <video> не умеет слать заголовок вовсе.
 * Поэтому бэкенд сам читает файл с камеры, сохраняя Range-запросы, а у нас
 * токен идёт в query — как у снимков и HLS.
 */
export default function CameraSDPanel({ cameraId, canManage }: { cameraId: string; canManage: boolean }) {
  const { t } = useTranslation()
  const { success, error: toastError } = useToast()
  const [st, setSt] = useState<CameraSDStatus | null>(null)
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState<string | null>(null)
  const [days, setDays] = useState<CameraSDDay[]>([])
  const [day, setDay] = useState<string>('')
  const [clips, setClips] = useState<CameraSDClip[]>([])
  const [clipsLoading, setClipsLoading] = useState(false)
  const [clip, setClip] = useState<string>('')
  const [split, setSplit] = useState<number>(20)
  const [maxUsage, setMaxUsage] = useState<number>(95)
  const [mode, setMode] = useState<string>('continuous')

  const applyStatus = useCallback((s: CameraSDStatus) => {
    setSt(s)
    // Поля настроек подтягиваем из камеры: иначе оператор увидит значение
    // по умолчанию вместо фактического, и «Сохранить» его же и запишет.
    if (s.split_min) setSplit(s.split_min)
    if (s.max_usage) setMaxUsage(s.max_usage)
    if (s.mode) setMode(s.mode)
  }, [])

  const loadDays = useCallback(async () => {
    try {
      const res = await cameraSDAPI.days(cameraId)
      setDays(res.data.days || [])
    } catch (e: any) {
      toastError(t('cameraSD.daysFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    }
  }, [cameraId, t, toastError])

  const check = useCallback(async (silent = false) => {
    if (!silent) setLoading(true)
    try {
      const res = await cameraSDAPI.status(cameraId)
      applyStatus(res.data)
    } catch (e: any) {
      toastError(t('cameraSD.checkFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      if (!silent) setLoading(false)
    }
  }, [cameraId, applyStatus, t, toastError])

  useEffect(() => {
    check()
    loadDays()
  }, [check, loadDays])

  const toggleRecording = async () => {
    if (!st) return
    setBusy('rec')
    try {
      const res = await cameraSDAPI.setRecords(cameraId, { enabled: !st.recording })
      applyStatus(res.data)
      success(st.recording ? t('cameraSD.recordingOff') : t('cameraSD.recordingOn'))
    } catch (e: any) {
      toastError(t('cameraSD.saveFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBusy(null)
    }
  }

  const saveSettings = async () => {
    setBusy('save')
    try {
      const res = await cameraSDAPI.setRecords(cameraId, {
        enabled: st?.recording ?? false,
        split_min: split,
        max_usage: maxUsage,
        mode,
      })
      applyStatus(res.data)
      success(t('cameraSD.saved'))
    } catch (e: any) {
      toastError(t('cameraSD.saveFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBusy(null)
    }
  }

  const openDay = async (d: string) => {
    setDay(d)
    setClip('')
    setClips([])
    setClipsLoading(true)
    try {
      const res = await cameraSDAPI.clips(cameraId, d)
      setClips(res.data.clips || [])
    } catch (e: any) {
      toastError(t('cameraSD.clipsFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setClipsLoading(false)
    }
  }

  // Размеры приходят в килобайтах, как их считает камера: в интерфейсе
  // гигабайты понятнее, чем десятки миллионов килобайт.
  const gb = (kb?: number) => (kb ? `${(kb / 1024 / 1024).toFixed(1)} ${t('cameraSD.gb')}` : '—')
  const mb = (bytes: number) => `${(bytes / 1024 / 1024).toFixed(1)} ${t('cameraSD.mb')}`

  const token = authToken() || ''
  const clipURL = clip && day
    ? cameraSDAPI.fileURL(cameraId, day, clip, token)
    : ''
  const clipDownloadURL = clip && day
    ? cameraSDAPI.fileURL(cameraId, day, clip, token, true)
    : ''

  // Карта заполнена почти под завязку: при maxUsage = 95 запись встанет
  // сама, и оператору полезно узнать об этом до, а не после.
  const usedPercent = st && st.total_kb ? Math.round((st.used_kb || 0) / st.total_kb * 100) : 0

  return (
    <div>
      <div className="card" style={{ padding: 16, marginBottom: 16 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 12 }}>
          <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <HardDrive size={16} />
            {t('cameraSD.title')}
          </h3>
          <button className="btn btn-outline btn-sm" onClick={() => { check(); loadDays() }} disabled={loading}>
            {loading ? <Loader2 size={14} className="spin" /> : <RefreshCw size={14} />}
            {t('cameraSD.refresh')}
          </button>
        </div>

        {st?.error && (
          <div style={{ display: 'flex', gap: 8, color: 'var(--warning, #d97706)', fontSize: 13 }}>
            <AlertCircle size={16} style={{ flexShrink: 0, marginTop: 2 }} />
            <span>{st.error}</span>
          </div>
        )}

        {st && !st.error && !st.present && (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('cameraSD.noCard')}</div>
        )}

        {st && !st.error && st.present && (
          <>
            <div className="info-grid">
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.model')}</div>
                <div>{st.model || '—'}</div>
              </div>
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.capacity')}</div>
                <div>{gb(st.total_kb)}</div>
              </div>
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.used')}</div>
                <div>{gb(st.used_kb)} ({usedPercent}%)</div>
              </div>
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.free')}</div>
                <div>{gb(st.avail_kb)}</div>
              </div>
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.fs')}</div>
                <div className="mono">{st.fs || '—'}</div>
              </div>
              <div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraSD.health')}</div>
                <div>{st.health || '—'}</div>
              </div>
            </div>
            {usedPercent >= 90 && st.recording && (
              <div style={{ marginTop: 12, fontSize: 13, display: 'flex', gap: 8, color: 'var(--warning, #d97706)' }}>
                <AlertCircle size={16} style={{ flexShrink: 0, marginTop: 2 }} />
                <span>{t('cameraSD.nearlyFull', { percent: usedPercent })}</span>
              </div>
            )}
          </>
        )}
      </div>

      {st && !st.error && st.present && (
        <div className="card" style={{ padding: 16, marginBottom: 16 }}>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12, marginBottom: 12 }}>
            <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
              <Video size={16} />
              {t('cameraSD.recordingTitle')}
            </h3>
            <button
              className={`btn ${st.recording ? 'btn-outline' : 'btn-primary'} btn-sm`}
              disabled={!canManage || busy !== null}
              onClick={toggleRecording}
            >
              {busy === 'rec' ? <Loader2 size={14} className="spin" /> : null}
              {st.recording ? t('cameraSD.stopRecording') : t('cameraSD.startRecording')}
            </button>
          </div>

          <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 12 }}>
            {st.recording ? t('cameraSD.recordingOnNow') : t('cameraSD.recordingOffNow')}
            {st.path && ` · ${st.path}`}
          </div>

          <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', alignItems: 'flex-end' }}>
            <label style={{ fontSize: 12 }}>
              <div style={{ color: 'var(--text-secondary)', marginBottom: 4 }}>{t('cameraSD.split')}</div>
              <input
                type="number" min={1} max={100} className="input" style={{ width: 90 }}
                value={split} disabled={!canManage}
                onChange={(e) => setSplit(Number(e.target.value))}
              />
            </label>
            <label style={{ fontSize: 12 }}>
              <div style={{ color: 'var(--text-secondary)', marginBottom: 4 }}>{t('cameraSD.maxUsage')}</div>
              <input
                type="number" min={50} max={98} className="input" style={{ width: 90 }}
                value={maxUsage} disabled={!canManage}
                onChange={(e) => setMaxUsage(Number(e.target.value))}
              />
            </label>
            <label style={{ fontSize: 12 }}>
              <div style={{ color: 'var(--text-secondary)', marginBottom: 4 }}>{t('cameraSD.mode')}</div>
              <select className="input" value={mode} disabled={!canManage} onChange={(e) => setMode(e.target.value)}>
                <option value="continuous">{t('cameraSD.modeContinuous')}</option>
                <option value="motion">{t('cameraSD.modeMotion')}</option>
              </select>
            </label>
            <button className="btn btn-primary btn-sm" disabled={!canManage || busy !== null} onClick={saveSettings}>
              {busy === 'save' ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
              {t('cameraSD.save')}
            </button>
          </div>
        </div>
      )}

      <div className="card" style={{ padding: 16 }}>
        <h3 style={{ fontSize: 15, margin: '0 0 12px' }}>{t('cameraSD.recordingsTitle')}</h3>

        {days.length === 0 && (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('cameraSD.noRecordings')}</div>
        )}

        {days.length > 0 && (
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', marginBottom: 12 }}>
            {days.map((d) => (
              <button
                key={d.name}
                className={`btn ${day === d.name ? 'btn-primary' : 'btn-outline'} btn-sm`}
                onClick={() => openDay(d.name)}
              >
                {d.name} <span style={{ opacity: 0.7 }}>({d.clips})</span>
              </button>
            ))}
          </div>
        )}

        {clipsLoading && (
          <div style={{ fontSize: 13, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Loader2 size={14} className="spin" />
            {t('cameraSD.loadingClips')}
          </div>
        )}

        {day && !clipsLoading && clips.length === 0 && (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('cameraSD.noClips')}</div>
        )}

        {clips.length > 0 && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 6, marginBottom: 12 }}>
            {clips.map((c) => (
              <div
                key={c.name}
                style={{
                  display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12,
                  padding: '8px 10px', borderRadius: 8, border: '1px solid var(--border)',
                }}
              >
                <div style={{ minWidth: 0 }}>
                  <div className="mono" style={{ fontSize: 13 }}>{day} {c.name}</div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {mb(c.size)} · {new Date(c.mtime * 1000).toLocaleTimeString()}
                  </div>
                </div>
                <button
                  className={`btn ${clip === c.name ? 'btn-primary' : 'btn-outline'} btn-sm`}
                  onClick={() => setClip(c.name)}
                >
                  <Video size={14} />
                  {t('cameraSD.play')}
                </button>
              </div>
            ))}
          </div>
        )}

        {clipURL && (
          <div>
            {/* Плеер пересоздаём под каждый клип (key): иначе браузер
                продолжит играть старый файл, когда выбран другой. */}
            <video
              key={clipURL}
              src={clipURL}
              controls
              autoPlay
              style={{ width: '100%', maxHeight: 480, background: '#000', borderRadius: 8 }}
            />
            <div style={{ marginTop: 8 }}>
              <a className="btn btn-outline btn-sm" href={clipDownloadURL}>
                <Download size={14} />
                {t('cameraSD.download')}
              </a>
            </div>
          </div>
        )}
      </div>
    </div>
  )
}
