import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  AlertCircle, DownloadCloud, Loader2, RefreshCw, Trash2, Upload, ShieldCheck,
} from 'lucide-react'
import {
  camerasAPI, cameraFirmwareAPI,
  type Camera, type CameraFirmwareImage, type CameraFirmwareStatus,
} from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'

/**
 * Страница «Прошивки устройств»: образы на нашем сервере и камеры OpenIPC.
 *
 * Зачем свой сервер образов. Камера обновляется штатным апдейтером
 * (sysupgrade), но тянет образ оттуда, где он лежит. Проверенную сборку
 * можно положить сюда и отдать камере с нашего сервера — тогда обновление
 * не зависит от доступа камеры в интернет и от того, что вышел новый
 * nightly-образ.
 *
 * Проверка и установка у каждого устройства свои: состояние камеры
 * спрашивается по SSH в её карточке, а здесь — тот же вопрос списком.
 */
export default function FirmwarePage() {
  const { t } = useTranslation()
  const { success, error: toastError } = useToast()
  const fileRef = useRef<HTMLInputElement>(null)
  const [uploading, setUploading] = useState(false)

  const { data: images, loading: imagesLoading, refetch: refetchImages } =
    useAsync<CameraFirmwareImage[]>(() => cameraFirmwareAPI.images(), [])
  const { data: cameras, loading: camerasLoading } =
    useAsync<Camera[]>(() => camerasAPI.list(), [])

  // Состояние прошивки по камерам: спрашиваем по кнопке, а не все разом —
  // каждая проверка это SSH-заход на камеру, и на парке из десятков камер
  // страница открывалась бы минутами.
  const [states, setStates] = useState<Record<string, CameraFirmwareStatus | 'loading'>>({})

  const opencameras = (cameras ?? []).filter((c) => c.vendor === 'openipc')

  const upload = async (file: File) => {
    setUploading(true)
    try {
      await cameraFirmwareAPI.upload(file)
      success(t('firmwarePage.uploaded', { name: file.name }))
      refetchImages()
    } catch (e: any) {
      toastError(t('firmwarePage.uploadFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setUploading(false)
      if (fileRef.current) fileRef.current.value = ''
    }
  }

  const remove = async (name: string) => {
    if (!window.confirm(t('firmwarePage.deleteConfirm', { name }))) return
    try {
      await cameraFirmwareAPI.remove(name)
      success(t('firmwarePage.deleted'))
      refetchImages()
    } catch (e: any) {
      toastError(t('firmwarePage.deleteFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    }
  }

  const check = async (cam: Camera) => {
    setStates((s) => ({ ...s, [cam.id]: 'loading' }))
    try {
      const res = await cameraFirmwareAPI.status(cam.id)
      setStates((s) => ({ ...s, [cam.id]: res.data }))
    } catch (e: any) {
      setStates((s) => ({
        ...s,
        [cam.id]: { supported: false, has_update: false, error: e?.response?.data?.error || e.message },
      }))
    }
  }

  const update = async (cam: Camera) => {
    const st = states[cam.id]
    if (!st || st === 'loading' || !st.builds) return
    const target = st.builds.find((b) => b.newer) ?? st.builds.find((b) => !b.installed)
    if (!target) return
    try {
      await cameraFirmwareAPI.update(
        cam.id,
        target.source === 'server' ? { image: target.image } : { build: target.build },
      )
      success(t('cameraFirmware.started'))
      // Итог станет виден после перезагрузки камеры: опрашиваем редко.
      window.setTimeout(() => check(cam), 60000)
    } catch (e: any) {
      toastError(t('cameraFirmware.startFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    }
  }

  return (
    <div>
      <div className="page-header">
        <h1>{t('firmwarePage.title')}</h1>
        <p>{t('firmwarePage.subtitle')}</p>
      </div>

      {/* Хранилище образов на нашем сервере. */}
      <div className="card" style={{ padding: 16, marginBottom: 16 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 12, gap: 12 }}>
          <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Upload size={16} />
            {t('firmwarePage.imagesTitle')}
          </h3>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <input
              ref={fileRef}
              type="file"
              accept=".tgz,.gz,.bin"
              style={{ display: 'none' }}
              onChange={(e) => {
                const f = e.target.files?.[0]
                if (f) upload(f)
              }}
            />
            <button
              className="btn btn-primary btn-sm"
              disabled={uploading}
              onClick={() => fileRef.current?.click()}
            >
              {uploading ? <Loader2 size={14} className="spin" /> : <Upload size={14} />}
              {t('firmwarePage.upload')}
            </button>
          </div>
        </div>
        <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 12px' }}>
          {t('firmwarePage.imagesHint')}
        </p>

        {imagesLoading && <Loader2 size={16} className="spin" />}
        {!imagesLoading && (!images || images.length === 0) && (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('firmwarePage.noImages')}</div>
        )}
        {images && images.length > 0 && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            {images.map((img) => (
              <div
                key={img.name}
                style={{
                  display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12,
                  padding: '8px 10px', borderRadius: 8, border: '1px solid var(--border)',
                }}
              >
                <div style={{ minWidth: 0 }}>
                  <div className="mono" style={{ fontSize: 13, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                    {img.name}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {img.platform || t('firmwarePage.platformUnknown')}
                    {` · ${(img.size / 1048576).toFixed(1)} ${t('firmwarePage.mb')}`}
                    {img.sha256 && ` · sha256 ${img.sha256.slice(0, 12)}…`}
                  </div>
                </div>
                <button
                  className="btn btn-outline btn-sm"
                  onClick={() => remove(img.name)}
                  title={t('firmwarePage.delete')}
                >
                  <Trash2 size={14} />
                </button>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* Камеры OpenIPC: проверка и обновление. */}
      <div className="card" style={{ padding: 16 }}>
        <h3 style={{ fontSize: 15, margin: '0 0 12px', display: 'flex', alignItems: 'center', gap: 8 }}>
          <ShieldCheck size={16} />
          {t('firmwarePage.devicesTitle')}
        </h3>

        {camerasLoading && <Loader2 size={16} className="spin" />}
        {!camerasLoading && opencameras.length === 0 && (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('firmwarePage.noDevices')}</div>
        )}

        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {opencameras.map((cam) => {
            const st = states[cam.id]
            const loading = st === 'loading'
            const status = st && st !== 'loading' ? st : null
            const canUpdate = status && !status.error && status.builds?.some((b) => b.newer)
            return (
              <div
                key={cam.id}
                style={{
                  display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12,
                  padding: '8px 10px', borderRadius: 8, border: '1px solid var(--border)',
                }}
              >
                <div style={{ minWidth: 0 }}>
                  <div style={{ fontSize: 13 }}>{cam.name}</div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }} className="mono">
                    {cam.ip}
                    {status && !status.error && ` · ${status.installed || '—'}${status.option ? ` (${status.option})` : ''}`}
                    {status && status.has_update && ` · ${t('firmwarePage.hasUpdate')}`}
                  </div>
                  {status?.error && (
                    <div style={{ fontSize: 11, color: 'var(--warning, #d97706)', display: 'flex', gap: 6, marginTop: 4 }}>
                      <AlertCircle size={12} style={{ flexShrink: 0, marginTop: 2 }} />
                      <span>{status.error}</span>
                    </div>
                  )}
                </div>
                <div style={{ display: 'flex', gap: 8 }}>
                  <button
                    className="btn btn-outline btn-sm"
                    disabled={loading}
                    onClick={() => check(cam)}
                  >
                    {loading ? <Loader2 size={14} className="spin" /> : <RefreshCw size={14} />}
                    {t('cameraFirmware.check')}
                  </button>
                  {canUpdate && (
                    <button className="btn btn-primary btn-sm" onClick={() => update(cam)}>
                      <DownloadCloud size={14} />
                      {t('cameraFirmware.update')}
                    </button>
                  )}
                </div>
              </div>
            )
          })}
        </div>
      </div>
    </div>
  )
}
