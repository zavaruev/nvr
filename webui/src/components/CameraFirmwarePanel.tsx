import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { AlertCircle, DownloadCloud, Loader2, RefreshCw, RotateCcw, Save, ShieldCheck, Trash2 } from 'lucide-react'
import {
  cameraBackupAPI, cameraFirmwareAPI,
  type CameraBackup, type CameraFirmwareStatus,
} from '../api/client'
import { useToast } from '../context/ToastContext'

/**
 * Раздел «Прошивка» карточки камеры: что установлено и что можно поставить.
 *
 * Проверка идёт штатным апдейтером самой камеры (sysupgrade) по SSH: он
 * один знает разметку флеша и проверяет целостность образа. Наш сервер
 * здесь только хранит загруженные оператором образы и отдаёт их камере,
 * если обновляться с сервера OpenIPC не хочется.
 *
 * Почему обновление не ждёт ответа: прошивка занимает минуты и перезагружает
 * камеру, поэтому запрос лишь запускает её, а итог оператор видит, когда
 * камера вернётся, — опросом статуса.
 */
export default function CameraFirmwarePanel({ cameraId }: { cameraId: string }) {
  const { t } = useTranslation()
  const { success, error: toastError } = useToast()
  const [st, setSt] = useState<CameraFirmwareStatus | null>(null)
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState<string | null>(null)
  const [started, setStarted] = useState<string | null>(null)
  const [backups, setBackups] = useState<CameraBackup[]>([])
  const [backupBusy, setBackupBusy] = useState(false)
  const pollRef = useRef<number | null>(null)

  const loadBackups = useCallback(async () => {
    try {
      const res = await cameraBackupAPI.list(cameraId)
      setBackups(res.data)
    } catch {
      // Список копий — вспомогательное: без него прошивка всё равно
      // проверяется, а ошибку чтения покажем при попытке обновления.
    }
  }, [cameraId])

  const makeBackup = async () => {
    setBackupBusy(true)
    try {
      const res = await cameraBackupAPI.create(cameraId)
      success(t('cameraBackup.created', { name: res.data.name }))
      await loadBackups()
    } catch (e: any) {
      toastError(t('cameraBackup.createFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBackupBusy(false)
    }
  }

  const restoreBackup = async (name: string) => {
    if (!window.confirm(t('cameraBackup.restoreConfirm', { name }))) return
    setBackupBusy(true)
    try {
      await cameraBackupAPI.restore(cameraId, name)
      success(t('cameraBackup.restored'))
      await check()
    } catch (e: any) {
      toastError(t('cameraBackup.restoreFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBackupBusy(false)
    }
  }

  const removeBackup = async (name: string) => {
    if (!window.confirm(t('cameraBackup.deleteConfirm', { name }))) return
    setBackupBusy(true)
    try {
      await cameraBackupAPI.remove(cameraId, name)
      success(t('cameraBackup.deleted'))
      await loadBackups()
    } catch (e: any) {
      toastError(t('cameraBackup.deleteFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBackupBusy(false)
    }
  }

  const check = useCallback(async (silent = false) => {
    if (!silent) setLoading(true)
    try {
      const res = await cameraFirmwareAPI.status(cameraId)
      setSt(res.data)
      return res.data
    } catch (e: any) {
      toastError(t('cameraFirmware.checkFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
      return null
    } finally {
      if (!silent) setLoading(false)
    }
  }, [cameraId, t, toastError])

  useEffect(() => {
    check()
    loadBackups()
    return () => {
      if (pollRef.current) window.clearInterval(pollRef.current)
    }
  }, [check, loadBackups])

  // Без резервной копии обновление не запускаем: сервер его тоже не
  // примет. Кнопка гаснет, а рядом видно, что нужно сделать копию.
  const noBackup = backups.length === 0

  const startUpdate = async (what: { build?: string; image?: string }, label: string) => {
    // Обновление переписывает раздел прошивки целиком, и настройки камеры
    // (пароль, SIP, потоки) могут сброситься — проверено на камере «на
    // гараже»: после обновления она просила первичную настройку. Поэтому
    // спрашиваем подтверждение до запуска, а не сообщаем после.
    if (!window.confirm(t('cameraFirmware.confirmUpdate', { what: label }))) return
    setBusy(label)
    try {
      await cameraFirmwareAPI.update(cameraId, what)
      setStarted(label)
      success(t('cameraFirmware.started'))
      // Пока камера прошивается и перезагружается, она не отвечает: опрашиваем
      // статус редко, чтобы не сыпать ошибками, и останавливаемся, когда
      // вернулся ответ с новой сборкой.
      const before = st?.installed
      let tries = 0
      if (pollRef.current) window.clearInterval(pollRef.current)
      pollRef.current = window.setInterval(async () => {
        tries++
        const next = await check(true)
        if (next && !next.error && next.installed && next.installed !== before) {
          window.clearInterval(pollRef.current!)
          pollRef.current = null
          setStarted(null)
          success(t('cameraFirmware.done', { build: next.installed }))
        } else if (tries > 20) {
          window.clearInterval(pollRef.current!)
          pollRef.current = null
          setStarted(null)
        }
      }, 15000)
    } catch (e: any) {
      toastError(t('cameraFirmware.startFailed') + (e?.response?.data?.error ? `: ${e.response.data.error}` : ''))
    } finally {
      setBusy(null)
    }
  }

  const optionLabel = st?.option === 'ultimate'
    ? t('cameraFirmware.optionUltimate')
    : st?.option === 'lite'
      ? t('cameraFirmware.optionLite')
      : ''

  return (
    <div>
      <div className="card" style={{ padding: 16, marginBottom: 16 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 12 }}>
          <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <ShieldCheck size={16} />
            {t('cameraFirmware.title')}
          </h3>
          <button
            className="btn btn-outline btn-sm"
            onClick={() => check()}
            disabled={loading}
          >
            {loading ? <Loader2 size={14} className="spin" /> : <RefreshCw size={14} />}
            {t('cameraFirmware.check')}
          </button>
        </div>

        {st?.error && (
          <div style={{ display: 'flex', gap: 8, color: 'var(--warning, #d97706)', fontSize: 13 }}>
            <AlertCircle size={16} style={{ flexShrink: 0, marginTop: 2 }} />
            <span>{st.error}</span>
          </div>
        )}

        {st && !st.error && (
          <div className="info-grid">
            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraFirmware.installed')}</div>
              <div className="mono">{st.installed || '—'}</div>
            </div>
            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraFirmware.build')}</div>
              <div>{optionLabel || '—'}</div>
            </div>
            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraFirmware.platform')}</div>
              <div className="mono">{st.platform || '—'}</div>
            </div>
            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('cameraFirmware.version')}</div>
              <div className="mono">{st.version || '—'}</div>
            </div>
          </div>
        )}

        {st?.overlay_ok === false && (
          <div style={{
            marginTop: 12, fontSize: 13, display: 'flex', gap: 8,
            color: 'var(--danger)', alignItems: 'flex-start',
          }}>
            <AlertCircle size={16} style={{ flexShrink: 0, marginTop: 2 }} />
            <span>{t('cameraFirmware.overlayTmpfs')}</span>
          </div>
        )}

        {started && (
          <div style={{ marginTop: 12, fontSize: 13, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Loader2 size={14} className="spin" />
            {t('cameraFirmware.inProgress', { what: started })}
          </div>
        )}
      </div>

      {/* Резервные копии настроек. Обновление прошивки переписывает раздел
          целиком и может сбросить настройки, поэтому без копии сервер
          обновление не запустит. Копия — снимок /etc/majestic.yaml с датой
          и именем камеры в названии. */}
      <div className="card" style={{ padding: 16, marginBottom: 16 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12, marginBottom: 12 }}>
          <h3 style={{ fontSize: 15, margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Save size={16} />
            {t('cameraBackup.title')}
          </h3>
          <button
            className="btn btn-outline btn-sm"
            disabled={backupBusy}
            onClick={makeBackup}
          >
            {backupBusy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
            {t('cameraBackup.create')}
          </button>
        </div>

        {noBackup ? (
          <div style={{ fontSize: 12, color: 'var(--warning, #d97706)' }}>
            {t('cameraBackup.needBeforeUpdate')}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            {backups.map((b) => (
              <div
                key={b.name}
                style={{
                  display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12,
                  padding: '8px 10px', borderRadius: 8, border: '1px solid var(--border)',
                }}
              >
                <div style={{ minWidth: 0 }}>
                  <div className="mono" style={{ fontSize: 12, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                    {b.name}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {new Date(b.created_at).toLocaleString()}
                    {b.build ? ` · ${b.build}` : ''}
                    {b.option ? ` (${b.option})` : ''}
                  </div>
                </div>
                <div style={{ display: 'flex', gap: 8 }}>
                  <button
                    className="btn btn-outline btn-sm"
                    disabled={backupBusy}
                    onClick={() => restoreBackup(b.name)}
                    title={t('cameraBackup.restore')}
                  >
                    <RotateCcw size={14} />
                    {t('cameraBackup.restore')}
                  </button>
                  <button
                    className="btn btn-outline btn-sm"
                    disabled={backupBusy}
                    onClick={() => removeBackup(b.name)}
                    title={t('cameraBackup.delete')}
                  >
                    <Trash2 size={14} />
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {st?.builds && st.builds.length > 0 && (
        <div className="card" style={{ padding: 16 }}>
          <h3 style={{ fontSize: 15, margin: '0 0 12px' }}>{t('cameraFirmware.available')}</h3>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            {/* Показываем только то, что имеет смысл выбрать: новые сборки,
                установленную и наши образы. Полный список из двадцати
                старых nightly-сборок с кнопкой «Обновить» у каждой лишь
                заставляет искать нужное и позволяет случайно откатиться. */}
            {st.builds.filter((b) => b.newer || b.installed || b.source === 'server').map((b) => {
              const key = b.source === 'server' ? `server:${b.image}` : `openipc:${b.build}`
              return (
                <div
                  key={key}
                  style={{
                    display: 'flex', alignItems: 'center', justifyContent: 'space-between',
                    gap: 12, padding: '8px 10px', borderRadius: 8,
                    border: '1px solid var(--border)',
                  }}
                >
                  <div style={{ minWidth: 0 }}>
                    <div className="mono" style={{ fontSize: 13, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                      {b.build}
                    </div>
                    <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                      {b.source === 'server' ? t('cameraFirmware.sourceServer') : t('cameraFirmware.sourceOpenIPC')}
                      {b.installed && ` · ${t('cameraFirmware.isInstalled')}`}
                      {b.newer && ` · ${t('cameraFirmware.isNewer')}`}
                    </div>
                  </div>
                  {!b.installed && (
                    <button
                      className="btn btn-primary btn-sm"
                      disabled={busy !== null || noBackup || backupBusy}
                      title={noBackup ? t('cameraBackup.needBeforeUpdate') : undefined}
                      onClick={() => startUpdate(
                        b.source === 'server' ? { image: b.image } : { build: b.build },
                        b.build,
                      )}
                    >
                      {busy === b.build ? <Loader2 size={14} className="spin" /> : <DownloadCloud size={14} />}
                      {t('cameraFirmware.update')}
                    </button>
                  )}
                </div>
              )
            })}
          </div>
        </div>
      )}
    </div>
  )
}
