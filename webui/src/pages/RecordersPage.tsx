import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Link } from 'react-router-dom'
import {
  AlertTriangle, CheckCircle2, HardDrive, Plus, RefreshCw, Server, Trash2,
  Video, X,
} from 'lucide-react'
import { Recorder, RecorderChannel, recordersAPI } from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'

/**
 * Регистраторы: чужие DVR/NVR/HVR в сети, их каналы и диск.
 *
 * Смысл страницы. Каналы на регистраторе появляются и пропадают без нашего
 * участия: камеру воткнули в разъём, включили запись, поставили диск.
 * Поэтому сервер сам опрашивает устройства, а страница показывает то, что
 * увидел: какие каналы живы, идёт ли запись, есть ли диск и сколько на нём
 * места. Отсюда же канал подключается к серверу обычной камерой по RTSP —
 * и дальше живёт своей жизнью: архив, детекции, всё остальное.
 */
export default function RecordersPage() {
  const { t } = useTranslation()
  const { data: recorders, loading, refetch } = useAsync(
    () => recordersAPI.list(),
    [],
  )
  const toast = useToast()
  // id регистратора, по которому сейчас идёт действие: кнопки этого
  // регистратора блокируются, чтобы не запустить опрос дважды.
  const [busy, setBusy] = useState('')
  // Модалка: null — закрыта, 'new' — новый регистратор, иначе — правка.
  const [modal, setModal] = useState<'new' | Recorder | null>(null)

  const list = recorders || []

  const pollNow = async (rec: Recorder) => {
    setBusy(rec.id)
    try {
      await recordersAPI.refresh(rec.id)
      await refetch()
      toast.success(t('recordersPage.updated'))
    } catch (err: any) {
      toast.error(err.response?.data?.error || t('recordersPage.pollFailed'))
    } finally {
      setBusy('')
    }
  }

  const remove = async (rec: Recorder) => {
    if (!window.confirm(t('recordersPage.deleteConfirm', { name: rec.name }))) return
    setBusy(rec.id)
    try {
      await recordersAPI.remove(rec.id)
      await refetch()
      toast.success(t('recordersPage.deleted'))
    } catch (err: any) {
      toast.error(err.response?.data?.error || t('recordersPage.saveFailed'))
    } finally {
      setBusy('')
    }
  }

  const attach = async (rec: Recorder, ch: RecorderChannel) => {
    setBusy(rec.id)
    try {
      const res = await recordersAPI.attach(rec.id, ch.number)
      await refetch()
      toast.success(
        t('recordersPage.attached', { n: ch.number + 1, name: res.data.name }),
      )
    } catch (err: any) {
      toast.error(err.response?.data?.error || t('recordersPage.attachFailed'))
    } finally {
      setBusy('')
    }
  }

  const detach = async (rec: Recorder, ch: RecorderChannel) => {
    setBusy(rec.id)
    try {
      await recordersAPI.detach(rec.id, ch.number)
      await refetch()
      toast.success(t('recordersPage.detached'))
    } catch (err: any) {
      toast.error(err.response?.data?.error || t('recordersPage.detachFailed'))
    } finally {
      setBusy('')
    }
  }

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div style={headerStyle}>
        <div>
          <h1 style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 22, margin: 0 }}>
            <Server size={22} />
            {t('recordersPage.title')}
          </h1>
          <p style={{ color: 'var(--text-secondary)', fontSize: 13, margin: '4px 0 0', maxWidth: 720 }}>
            {t('recordersPage.subtitle')}
          </p>
        </div>
        <div style={{ display: 'flex', gap: 8 }}>
          <button className="btn btn-outline" onClick={() => refetch()} title={t('recordersPage.refreshHint')}>
            <RefreshCw size={14} />
            {t('recordersPage.refresh')}
          </button>
          <button className="btn btn-primary" onClick={() => setModal('new')}>
            <Plus size={14} />
            {t('recordersPage.add')}
          </button>
        </div>
      </div>

      {list.length === 0 ? (
        <div className="card" style={{ padding: 32, textAlign: 'center' }}>
          <Server size={36} style={{ opacity: 0.4 }} />
          <p style={{ margin: '12px 0 4px', fontWeight: 600 }}>{t('recordersPage.empty')}</p>
          <p style={{ margin: 0, color: 'var(--text-secondary)', fontSize: 13 }}>
            {t('recordersPage.emptyHint')}
          </p>
        </div>
      ) : (
        <div style={{ display: 'grid', gap: 16 }}>
          {list.map((rec) => (
            <RecorderCard
              key={rec.id}
              rec={rec}
              busy={busy === rec.id}
              onPoll={() => pollNow(rec)}
              onEdit={() => setModal(rec)}
              onDelete={() => remove(rec)}
              onAttach={(ch) => attach(rec, ch)}
              onDetach={(ch) => detach(rec, ch)}
            />
          ))}
        </div>
      )}

      {modal && (
        <RecorderModal
          recorder={modal === 'new' ? null : modal}
          onClose={() => setModal(null)}
          onSaved={async () => {
            setModal(null)
            await refetch()
          }}
        />
      )}
    </div>
  )
}

const headerStyle: React.CSSProperties = {
  display: 'flex',
  justifyContent: 'space-between',
  alignItems: 'flex-start',
  gap: 16,
  marginBottom: 16,
}

/** Формат объёма в гигабайтах: мегабайты в карточке читаются плохо. */
function gb(mb: number) {
  if (mb >= 1024) return `${(mb / 1024).toFixed(1)} ГБ`
  return `${mb} МБ`
}

function RecorderCard({
  rec, busy, onPoll, onEdit, onDelete, onAttach, onDetach,
}: {
  rec: Recorder
  busy: boolean
  onPoll: () => void
  onEdit: () => void
  onDelete: () => void
  onAttach: (ch: RecorderChannel) => void
  onDetach: (ch: RecorderChannel) => void
}) {
  const { t } = useTranslation()

  // Расхождение часов: архив регистратора живёт по его времени, и если оно
  // сильно отстаёт или убежало, оператор должен это видеть — иначе записи с
  // регистратора будут искаться не в том месте шкалы.
  const skewMin = rec.device_time
    ? Math.round(Math.abs(Date.now() - new Date(rec.device_time).getTime()) / 60000)
    : 0

  return (
    <div className="card" style={{ padding: 16 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', gap: 12 }}>
        <div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <span style={{ fontWeight: 600, fontSize: 16 }}>{rec.name}</span>
            <span style={vendorBadge}>{rec.vendor}</span>
            {rec.online ? (
              <span style={{ ...stateBadge, color: '#2e7d32' }}>
                <CheckCircle2 size={13} /> {t('recordersPage.online')}
              </span>
            ) : (
              <span style={{ ...stateBadge, color: '#c62828' }}>
                <AlertTriangle size={13} /> {t('recordersPage.offline')}
              </span>
            )}
          </div>
          <div style={{ color: 'var(--text-secondary)', fontSize: 13, marginTop: 4 }}>
            {rec.host}:{rec.port}
            {rec.model ? ` · ${t('recordersPage.model')} ${rec.model}` : ''}
            {rec.firmware ? ` · ${t('recordersPage.firmware')} ${rec.firmware}` : ''}
            {rec.serial ? ` · ${t('recordersPage.serial')} ${rec.serial}` : ''}
          </div>
          {rec.channels_total > 0 && (
            <div style={{ color: 'var(--text-secondary)', fontSize: 13, marginTop: 2 }}>
              {t('recordersPage.attachedCount', { n: rec.attached, total: rec.channels_total })}
            </div>
          )}
        </div>
        <div style={{ display: 'flex', gap: 6, flexShrink: 0 }}>
          <button className="btn btn-outline btn-sm" onClick={onPoll} disabled={busy}
            title={t('recordersPage.pollNowHint')}>
            <RefreshCw size={13} />
          </button>
          <button className="btn btn-outline btn-sm" onClick={onEdit} disabled={busy}
            title={t('recordersPage.editHint')}>
            {t('recordersPage.edit')}
          </button>
          <button className="btn btn-outline btn-sm" onClick={onDelete} disabled={busy}
            title={t('recordersPage.deleteHint')}>
            <Trash2 size={13} />
          </button>
        </div>
      </div>

      {!rec.online && rec.last_error && (
        <div style={errorBox}>
          <strong>{t('recordersPage.lastError')}:</strong> {rec.last_error}
        </div>
      )}

      {rec.device_time && skewMin > 2 && (
        <div style={warnBox}>
          <AlertTriangle size={14} />
          {t('recordersPage.deviceTime')}: {new Date(rec.device_time).toLocaleString('ru-RU')}
          {' · '}
          {t('recordersPage.timeSkew', { min: skewMin })}
        </div>
      )}

      {/* Диск */}
      <div style={{ marginTop: 14 }}>
        <div style={sectionTitle}>
          <HardDrive size={14} /> {t('recordersPage.disk')}
        </div>
        {rec.disks.length === 0 ? (
          <div style={{ color: '#b26a00', fontSize: 13, display: 'flex', alignItems: 'center', gap: 6 }}>
            <AlertTriangle size={14} />
            {t('recordersPage.diskNone')}
          </div>
        ) : (
          <div style={{ display: 'grid', gap: 6 }}>
            {rec.disks.map((d, i) => {
              const usedPct = d.size_mb > 0
                ? Math.min(100, Math.round(((d.size_mb - d.free_mb) / d.size_mb) * 100))
                : 0
              return (
                <div key={`${d.number}-${i}`} style={{ fontSize: 13 }}>
                  <div style={{ display: 'flex', justifyContent: 'space-between' }}>
                    <span>{t('recordersPage.diskPart', { n: d.number + 1 })}</span>
                    <span style={{ color: 'var(--text-secondary)' }}>
                      {t('recordersPage.diskFree', { free: gb(d.free_mb), total: gb(d.size_mb) })}
                    </span>
                  </div>
                  <div style={{ height: 6, borderRadius: 3, background: 'var(--border, #e0e0e0)', marginTop: 4 }}>
                    <div style={{
                      width: `${usedPct}%`, height: 6, borderRadius: 3,
                      background: usedPct > 90 ? '#c62828' : '#2e7d32',
                    }} />
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </div>

      {/* Каналы */}
      <div style={{ marginTop: 14 }}>
        <div style={sectionTitle}>
          <Video size={14} /> {t('recordersPage.channels')}
        </div>
        {rec.channels.length === 0 ? (
          <div style={{ color: 'var(--text-secondary)', fontSize: 13 }}>
            {t('recordersPage.channelsEmpty')}
          </div>
        ) : (
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
            <tbody>
              {rec.channels.map((ch) => (
                <tr key={ch.number} style={{ borderTop: '1px solid var(--border, #eee)' }}>
                  <td style={{ padding: '6px 4px', width: 90 }}>
                    {t('recordersPage.channelN', { n: ch.number + 1 })}
                  </td>
                  <td style={{ padding: '6px 4px', width: 150 }}>
                    {ch.online ? (
                      <span style={{ color: '#2e7d32' }}>
                        {t('recordersPage.stream')} · {ch.bitrate} кбит/с
                      </span>
                    ) : (
                      <span style={{ color: 'var(--text-secondary)' }}>
                        {t('recordersPage.noSignal')}
                      </span>
                    )}
                  </td>
                  <td style={{ padding: '6px 4px', width: 130, color: 'var(--text-secondary)' }}>
                    {ch.recording ? t('recordersPage.recording') : t('recordersPage.notRecording')}
                  </td>
                  <td style={{ padding: '6px 4px', textAlign: 'right' }}>
                    {ch.camera_id ? (
                      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
                        <Link to={`/cameras/${ch.camera_id}`}>{ch.camera_name}</Link>
                        <button className="btn btn-outline btn-sm" disabled={busy}
                          onClick={() => onDetach(ch)} title={t('recordersPage.detachHint')}>
                          {t('recordersPage.detach')}
                        </button>
                      </span>
                    ) : (
                      <button className="btn btn-outline btn-sm" disabled={busy}
                        onClick={() => onAttach(ch)} title={t('recordersPage.attachHint')}>
                        {t('recordersPage.attach')}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </div>
  )
}

const vendorBadge: React.CSSProperties = {
  fontSize: 11,
  padding: '2px 8px',
  borderRadius: 10,
  background: 'var(--bg-secondary, #f0f0f0)',
  color: 'var(--text-secondary)',
  textTransform: 'uppercase',
  letterSpacing: 0.4,
}

const stateBadge: React.CSSProperties = {
  display: 'inline-flex',
  alignItems: 'center',
  gap: 4,
  fontSize: 12,
}

const sectionTitle: React.CSSProperties = {
  display: 'flex',
  alignItems: 'center',
  gap: 6,
  fontWeight: 600,
  fontSize: 13,
  marginBottom: 6,
}

const errorBox: React.CSSProperties = {
  marginTop: 10,
  padding: '8px 10px',
  borderRadius: 6,
  background: 'rgba(198,40,40,0.08)',
  color: '#c62828',
  fontSize: 13,
}

const warnBox: React.CSSProperties = {
  marginTop: 10,
  padding: '8px 10px',
  borderRadius: 6,
  background: 'rgba(178,106,0,0.1)',
  color: '#b26a00',
  fontSize: 13,
  display: 'flex',
  alignItems: 'center',
  gap: 6,
}

/** Модалка заведения и правки регистратора. */
function RecorderModal({
  recorder, onClose, onSaved,
}: {
  recorder: Recorder | null
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const toast = useToast()
  const [name, setName] = useState(recorder?.name || '')
  const [vendor, setVendor] = useState(recorder?.vendor || 'xiongmai')
  const [host, setHost] = useState(recorder?.host || '')
  const [port, setPort] = useState(recorder ? String(recorder.port || '') : '')
  const [username, setUsername] = useState(recorder?.username || '')
  const [password, setPassword] = useState('')
  const [saving, setSaving] = useState(false)

  const save = async () => {
    if (!name.trim() || !host.trim()) {
      toast.error(t('recordersPage.needNameHost'))
      return
    }
    setSaving(true)
    try {
      const body = {
        name: name.trim(),
        vendor,
        host: host.trim(),
        port: port.trim() ? Number(port) : undefined,
        username: username.trim(),
        // Пустой пароль при правке означает «не менять»: иначе оператор,
        // поправивший только адрес, стёр бы пароль регистратора.
        password: password || (recorder ? undefined : ''),
      }
      if (recorder) {
        await recordersAPI.update(recorder.id, body)
      } else {
        await recordersAPI.create(body)
      }
      toast.success(t('recordersPage.saved'))
      onSaved()
    } catch (err: any) {
      toast.error(err.response?.data?.error || t('recordersPage.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <div style={overlayStyle} onClick={onClose}>
      <div className="card" style={{ width: 460, maxWidth: '92vw', padding: 20 }}
        onClick={(e) => e.stopPropagation()}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 14 }}>
          <h3 style={{ margin: 0, fontSize: 17 }}>
            {recorder ? t('recordersPage.editTitle') : t('recordersPage.addTitle')}
          </h3>
          <button className="btn btn-outline btn-sm" onClick={onClose}>
            <X size={13} />
          </button>
        </div>

        <Field label={t('recordersPage.name')}>
          <input className="input" value={name} onChange={(e) => setName(e.target.value)}
            placeholder={t('recordersPage.namePlaceholder')} autoFocus />
        </Field>

        <Field label={t('recordersPage.vendor')}>
          <select className="input" value={vendor} onChange={(e) => setVendor(e.target.value)}>
            <option value="xiongmai">{t('recordersPage.vendorXiongmai')}</option>
            <option value="hikvision">{t('recordersPage.vendorHikvision')}</option>
          </select>
        </Field>

        <Field label={t('recordersPage.host')}>
          <input className="input" value={host} onChange={(e) => setHost(e.target.value)}
            placeholder={t('recordersPage.hostPlaceholder')} />
        </Field>

        <Field label={t('recordersPage.port')} hint={t('recordersPage.portHint')}>
          <input className="input" value={port} onChange={(e) => setPort(e.target.value)}
            placeholder={vendor === 'hikvision' ? '80' : '34567'} inputMode="numeric" />
        </Field>

        <Field label={t('recordersPage.username')}>
          <input className="input" value={username} onChange={(e) => setUsername(e.target.value)}
            placeholder="admin" autoComplete="off" />
        </Field>

        <Field label={t('recordersPage.password')}
          hint={recorder ? t('recordersPage.passwordKeep') : undefined}>
          <input className="input" type="password" value={password}
            onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" />
        </Field>

        <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8, marginTop: 16 }}>
          <button className="btn btn-outline" onClick={onClose} disabled={saving}>
            {t('recordersPage.cancel')}
          </button>
          <button className="btn btn-primary" onClick={save} disabled={saving}>
            {t('recordersPage.save')}
          </button>
        </div>
      </div>
    </div>
  )
}

function Field({
  label, hint, children,
}: {
  label: string
  hint?: string
  children: React.ReactNode
}) {
  return (
    <label style={{ display: 'block', marginBottom: 10 }}>
      <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 4 }}>{label}</div>
      {children}
      {hint && (
        <div style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 3 }}>{hint}</div>
      )}
    </label>
  )
}

const overlayStyle: React.CSSProperties = {
  position: 'fixed',
  inset: 0,
  background: 'rgba(0,0,0,0.45)',
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'center',
  zIndex: 1000,
}
