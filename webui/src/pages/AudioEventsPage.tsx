import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { audioAPI, facesAPI, usersAPI, voicesAPI, type AudioEvent, type VoicePrint } from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'
import {
  Volume2, RefreshCw, Loader2, Mic, Music,
  AlertTriangle, Siren, Dog, Car, Zap, GlassWater, MessageCircle, X,
} from 'lucide-react'

/**
 * Значки по классам звуковых событий.
 *
 * Иконка помогает мгновенно отличить тревожные события (выстрел, крик)
 * от бытовых (музыка, речь), поэтому у каждого класса она своя.
 */
const CLASS_ICONS: Record<string, React.ReactNode> = {
  speech: <Mic size={16} />,
  shout: <Mic size={16} />,
  scream: <AlertTriangle size={16} />,
  gunshot: <Zap size={16} />,
  explosion: <Zap size={16} />,
  glass_break: <GlassWater size={16} />,
  dog: <Dog size={16} />,
  car_alarm: <Car size={16} />,
  alarm: <Siren size={16} />,
  music: <Music size={16} />,
  // Published by voice_gateway (nvr_events.py), not by YAMNet: the wake
  // word is an audio event the NVR's classifier cannot detect.
  wake_word: <MessageCircle size={16} />,
}

/** Классы, которые считаются тревожными — подсвечиваем красным. */
const ALERT_CLASSES = new Set(['gunshot', 'explosion', 'scream', 'glass_break', 'shout', 'alarm'])

/**
 * Подписи к классам звуков.
 *
 * Класс приходит с сервера кодом (gunshot, glass_break), подпись ставит
 * интерфейс: рядом с кодом русская строка оказалась бы русской на всех
 * языках сразу.
 */
const CLASS_KEYS: Record<string, string> = {
  speech: 'audioEventsPage.classSpeech',
  shout: 'audioEventsPage.classShout',
  scream: 'audioEventsPage.classScream',
  gunshot: 'audioEventsPage.classGunshot',
  explosion: 'audioEventsPage.classExplosion',
  glass_break: 'audioEventsPage.classGlassBreak',
  dog: 'audioEventsPage.classDog',
  car_alarm: 'audioEventsPage.classCarAlarm',
  alarm: 'audioEventsPage.classAlarm',
  music: 'audioEventsPage.classMusic',
  wake_word: 'audioEventsPage.classWakeWord',
}

/** Подпись поля в модалке: селект без подписи читается как «ещё одна настройка». */
const captionStyle: React.CSSProperties = {
  fontSize: 12, color: 'var(--text-secondary)', marginBottom: -6,
}

export default function AudioEventsPage() {
  const { t } = useTranslation()
  const toast = useToast()
  const [page, setPage] = useState(1)
  const [classFilter, setClassFilter] = useState('')
  // Голосовые отпечатки: эталоны голосов («кто сказал») и запись нового
  // эталона по уже случившейся фразе.
  const [voices, setVoices] = useState<VoicePrint[]>([])
  const [users, setUsers] = useState<{ id: string; username: string }[]>([])
  const [faces, setFaces] = useState<{ id: string; name: string; user_id?: string | null }[]>([])
  const [enroll, setEnroll] = useState<{ event: AudioEvent; name: string; userId: string; faceId: string } | null>(null)
  // Загрузка эталона голоса файлом: голосовое из мессенджера или запись
  // с телефона — не дожидаясь, пока человек что-то скажет перед камерой.
  const [upload, setUpload] = useState<{ file: File | null; name: string; userId: string } | null>(null)
  const [busy, setBusy] = useState(false)

  const loadVoices = useCallback(() => {
    voicesAPI.list()
      .then((r) => setVoices(r.data.voices ?? []))
      .catch(() => {})
  }, [])

  useEffect(() => {
    loadVoices()
    usersAPI.list()
      .then((r) => setUsers((r.data ?? []).map((u) => ({ id: u.id, username: u.username }))))
      .catch(() => {})
    // Люди справочника лиц для выбора в модалке записи: лицо-якорь
    // связывает голос с карточкой того же человека.
    facesAPI.list(true)
      .then((r) => setFaces((r.data.faces ?? []).map((f) => ({ id: f.id, name: f.name, user_id: f.user_id }))))
      .catch(() => {})
  }, [loadVoices])

  const saveEnroll = async () => {
    if (!enroll || !enroll.name.trim()) return
    setBusy(true)
    try {
      await voicesAPI.create({
        event_id: enroll.event.id,
        name: enroll.name.trim(),
        ...(enroll.userId ? { user_id: enroll.userId } : {}),
        ...(enroll.faceId ? { face_id: enroll.faceId } : {}),
      })
      setEnroll(null)
      loadVoices()
      toast.success(t('audioEventsPage.voiceEnrolled'))
      refetch()
    } catch (e: any) {
      toast.error(e?.response?.data?.error || t('audioEventsPage.voiceEnrollFailed'))
    } finally {
      setBusy(false)
    }
  }

  const saveUpload = async () => {
    if (!upload || !upload.file || !upload.name.trim()) return
    setBusy(true)
    try {
      await voicesAPI.fromAudio({
        file: upload.file,
        name: upload.name.trim(),
        ...(upload.userId ? { user_id: upload.userId } : {}),
      })
      setUpload(null)
      loadVoices()
      toast.success(t('audioEventsPage.voiceUploaded'))
    } catch (e: any) {
      toast.error(e?.response?.data?.error || t('audioEventsPage.voiceUploadFailed'))
    } finally {
      setBusy(false)
    }
  }

  const removeVoice = async (v: VoicePrint) => {
    if (!window.confirm(t('audioEventsPage.voiceDeleteConfirm', { name: v.name }))) return
    try {
      await voicesAPI.remove(v.id)
      loadVoices()
      toast.success(t('audioEventsPage.voiceDeleted'))
    } catch {
      toast.error(t('audioEventsPage.voiceEnrollFailed'))
    }
  }

  const { data, loading, error, refetch } = useAsync(
    () => audioAPI.events({
      page,
      page_size: 50,
      ...(classFilter ? { event_class: classFilter } : {}),
    }),
    [page, classFilter],
  )

  const events = data?.events || []
  const total = data?.total || 0
  const pages = Math.max(1, Math.ceil(total / 50))

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('audioEventsPage.title')}</h1>
          <p style={{ color: 'var(--text-secondary)', marginTop: 4 }}>
            {t('audioEventsPage.subtitle')}
          </p>
        </div>
        <button className="btn btn-outline btn-sm" onClick={() => refetch()}>
          <RefreshCw size={16} />
          {t('audioEventsPage.refresh')}
        </button>
      </div>

      {/* Фильтр по классу */}
      <div className="card" style={{ marginBottom: 16, display: 'flex', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
        <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{t('audioEventsPage.classLabel')}</span>
        <button
          className={`btn btn-sm ${classFilter === '' ? 'btn-primary' : 'btn-outline'}`}
          onClick={() => { setClassFilter(''); setPage(1) }}
        >
          {t('audioEventsPage.all')}
        </button>
        {Object.entries(CLASS_KEYS).map(([value, key]) => (
          <button
            key={value}
            className={`btn btn-sm ${classFilter === value ? 'btn-primary' : 'btn-outline'}`}
            onClick={() => { setClassFilter(value); setPage(1) }}
            style={{ display: 'flex', alignItems: 'center', gap: 5 }}
          >
            {CLASS_ICONS[value]}
            {t(key)}
          </button>
        ))}
      </div>

      {/* Голоса: эталоны, по которым сервер узнаёт говорящего. Эталон
          пишется по событию речи (кнопка «Запомнить голос» в строке). */}
      <div className="card" style={{ marginBottom: 16, display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
        <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('audioEventsPage.voices')}
        </span>
          {voices.map((v) => (
            <span key={v.id} style={{
              display: 'flex', alignItems: 'center', gap: 6, fontSize: 12,
              padding: '2px 8px', borderRadius: 999, border: '1px solid var(--border)',
            }}>
              {v.name}{v.user_name ? ` · ${v.user_name}` : ''}
              <button
                onClick={() => void removeVoice(v)}
                title={t('audioEventsPage.voiceRemove')}
                style={{ background: 'none', border: 'none', cursor: 'pointer', padding: 0, color: 'var(--text-secondary)' }}
              >
                <X size={12} />
              </button>
            </span>
          ))}
        <button
          className="btn btn-outline btn-sm"
          style={{ fontSize: 12 }}
          onClick={() => setUpload({ file: null, name: '', userId: '' })}
        >
          {t('audioEventsPage.uploadVoice')}
        </button>
      </div>

      <div className="card">
        {loading ? (
          <div style={{ textAlign: 'center', padding: 32, color: 'var(--text-secondary)' }}>
            <Loader2 size={24} className="spin" />
          </div>
        ) : error ? (
          <div style={{ textAlign: 'center', padding: 32, color: 'var(--danger)' }}>
            {t('audioEventsPage.loadFailed', { error })}
          </div>
        ) : events.length === 0 ? (
          <div style={{ textAlign: 'center', padding: 40, color: 'var(--text-secondary)' }}>
            <Volume2 size={40} style={{ opacity: 0.2, marginBottom: 12 }} />
            <p>{t('audioEventsPage.empty')}</p>
            <p style={{ fontSize: 13, marginTop: 6 }}>
              {t('audioEventsPage.emptyHint')}
            </p>
          </div>
        ) : (
          <>
            <div style={{ fontSize: 13, color: 'var(--text-secondary)', marginBottom: 12 }}>
              {t('audioEventsPage.total', { count: total })}
            </div>
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>{t('audioEventsPage.thTime')}</th>
                    <th>{t('audioEventsPage.thCamera')}</th>
                    <th>{t('audioEventsPage.thClass')}</th>
                    <th>{t('audioEventsPage.thTranscript')}</th>
                    <th>{t('audioEventsPage.thClip')}</th>
                    <th>{t('audioEventsPage.thConfidence')}</th>
                    <th>{t('audioEventsPage.thLoudness')}</th>
                    <th>{t('audioEventsPage.thDuration')}</th>
                  </tr>
                </thead>
                <tbody>
                  {events.map((ev: AudioEvent) => {
                    const alert = ALERT_CLASSES.has(ev.event_class)
                    return (
                      <tr key={ev.id}>
                        <td style={{ fontSize: 13, whiteSpace: 'nowrap' }}>
                          {new Date(ev.timestamp).toLocaleString()}
                        </td>
                        <td style={{ fontSize: 13 }}>
                          {/* Камера, откуда пришёл звук: в журнале события
                              со всех камер сразу, и без неё непонятно, где
                              это кричали. У событий, чью камеру уже
                              удалили, остаётся короткий id. */}
                          {ev.camera_name || (
                            <span style={{ fontFamily: 'monospace', fontSize: 12, color: 'var(--text-secondary)' }}>
                              {ev.camera_id.slice(0, 8)}
                            </span>
                          )}
                        </td>
                        <td>
                          <span style={{
                            display: 'flex', alignItems: 'center', gap: 6,
                            color: alert ? 'var(--danger)' : undefined,
                            fontWeight: alert ? 600 : undefined,
                          }}>
                            {CLASS_ICONS[ev.event_class] || <Volume2 size={16} />}
                            {CLASS_KEYS[ev.event_class] ? t(CLASS_KEYS[ev.event_class]) : ev.event_class}
                          </span>
                        </td>
                        <td style={{ fontSize: 13 }}>
                          {/* Текст фразы есть только у речевых событий: у
                              крика и выстрела его нет, и пустая колонка
                              была бы шумом. */}
                          {ev.transcript ? <em>{ev.transcript}</em> : '—'}
                          {ev.metadata?.speaker && (
                            <div style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 2 }}>
                              {t('audioEventsPage.speaker', {
                                name: ev.metadata.speaker.name,
                                value: Math.round(ev.metadata.speaker.similarity * 100),
                              })}
                            </div>
                          )}
                          {ev.event_class === 'speech' && ev.metadata?.speaker_model && (
                            <button
                              className="btn btn-outline btn-sm"
                              style={{ marginTop: 4, fontSize: 11, padding: '1px 6px' }}
                              onClick={() => setEnroll({ event: ev, name: ev.metadata?.speaker?.name || '', userId: '', faceId: '' })}
                            >
                              {t('audioEventsPage.enrollVoice')}
                            </button>
                          )}
                        </td>
                        <td>
                          {/* Звук события: играем прямо в строке. У старых
                              событий клипа нет — прочерк, а не пустой плеер. */}
                          {ev.clip_path ? (
                            <audio
                              controls
                              preload="none"
                              src={audioAPI.clipUrl(ev.id)}
                              style={{ height: 30, width: 190 }}
                            />
                          ) : '—'}
                        </td>
                        <td>
                          {/* Полоса уверенности: нагляднее числа при просмотре ленты */}
                          <span style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                            <span style={{
                              width: 60, height: 6, borderRadius: 3,
                              background: 'var(--border)', overflow: 'hidden',
                            }}>
                              <span style={{
                                display: 'block',
                                width: `${ev.confidence * 100}%`,
                                height: '100%',
                                background: ev.confidence > 0.6 ? 'var(--success)' : 'var(--warning)',
                              }} />
                            </span>
                            <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                              {(ev.confidence * 100).toFixed(0)}%
                            </span>
                          </span>
                        </td>
                        <td style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                          {ev.loudness_db != null ? t('audioEventsPage.decibels', { value: ev.loudness_db.toFixed(0) }) : '—'}
                        </td>
                        <td style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                          {ev.duration_sec != null ? t('audioEventsPage.seconds', { value: ev.duration_sec.toFixed(1) }) : '—'}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>

            {/* Постраничная навигация */}
            {pages > 1 && (
              <div style={{ display: 'flex', gap: 8, alignItems: 'center', justifyContent: 'center', marginTop: 16 }}>
                <button className="btn btn-outline btn-sm" disabled={page <= 1}
                  onClick={() => setPage((p) => p - 1)}>
                  {t('audioEventsPage.back')}
                </button>
                <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                  {t('audioEventsPage.pageOf', { page, pages })}
                </span>
                <button className="btn btn-outline btn-sm" disabled={page >= pages}
                  onClick={() => setPage((p) => p + 1)}>
                  {t('audioEventsPage.forward')}
                </button>
              </div>
            )}
          </>
        )}
      </div>

      {upload && (
        <div
          onClick={() => setUpload(null)}
          style={{
            position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.6)',
            display: 'flex', alignItems: 'center', justifyContent: 'center',
            zIndex: 1000, padding: 20,
          }}
        >
          <div
            onClick={(e) => e.stopPropagation()}
            className="card"
            style={{ maxWidth: 460, width: '100%', display: 'grid', gap: 10 }}
          >
            <h3 style={{ margin: 0, fontSize: 15 }}>{t('audioEventsPage.uploadTitle')}</h3>
            <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {t('audioEventsPage.uploadHint')}
            </div>
            <label style={captionStyle}>{t('audioEventsPage.fieldFile')}</label>
            <input
              type="file"
              accept="audio/*"
              className="input"
              onChange={(e) => setUpload({ ...upload, file: e.target.files?.[0] || null })}
            />
            <label style={captionStyle}>{t('audioEventsPage.fieldName')}</label>
            <input
              className="input"
              placeholder={t('audioEventsPage.enrollName')}
              value={upload.name}
              onChange={(e) => setUpload({ ...upload, name: e.target.value })}
            />
            <label style={captionStyle}>{t('audioEventsPage.fieldUser')}</label>
            <select
              className="input"
              value={upload.userId}
              onChange={(e) => setUpload({ ...upload, userId: e.target.value })}
            >
              <option value="">{t('audioEventsPage.enrollNoUser')}</option>
              {users.map((u) => (
                <option key={u.id} value={u.id}>{u.username}</option>
              ))}
            </select>
            <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
              {t('audioEventsPage.fieldUserHint')}
            </div>
            <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
              <button className="btn btn-outline btn-sm" onClick={() => setUpload(null)}>
                {t('audioEventsPage.cancel')}
              </button>
              <button
                className="btn btn-primary btn-sm"
                disabled={busy || !upload.file || !upload.name.trim()}
                onClick={() => void saveUpload()}
              >
                {t('audioEventsPage.enrollSave')}
              </button>
            </div>
          </div>
        </div>
      )}

      {enroll && (
        <div
          onClick={() => setEnroll(null)}
          style={{
            position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.6)',
            display: 'flex', alignItems: 'center', justifyContent: 'center',
            zIndex: 1000, padding: 20,
          }}
        >
          <div
            onClick={(e) => e.stopPropagation()}
            className="card"
            style={{ maxWidth: 420, width: '100%', display: 'grid', gap: 10 }}
          >
            <h3 style={{ margin: 0, fontSize: 15 }}>{t('audioEventsPage.enrollTitle')}</h3>
            <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              «{enroll.event.transcript}»
            </div>
            <label style={captionStyle}>{t('audioEventsPage.fieldName')}</label>
            <input
              className="input"
              placeholder={t('audioEventsPage.enrollName')}
              value={enroll.name}
              onChange={(e) => setEnroll({ ...enroll, name: e.target.value })}
            />
            {faces.length > 0 && (
              <>
                <label style={captionStyle}>{t('audioEventsPage.fieldFace')}</label>
                <select
                  className="input"
                  value={enroll.faceId}
                  onChange={(e) => {
                    const face = faces.find((f) => f.id === e.target.value)
                    // Выбор человека подставляет его имя, а если у лица
                    // есть учётная запись — и её: голос заводится сразу
                    // за карточкой человека, а не третьим именем.
                    setEnroll({
                      ...enroll,
                      faceId: e.target.value,
                      ...(face
                        ? { name: face.name, userId: face.user_id || enroll.userId }
                        : {}),
                    })
                  }}
                >
                  <option value="">{t('audioEventsPage.fieldFaceNone')}</option>
                  {faces.map((f) => (
                    <option key={f.id} value={f.id}>{f.name}</option>
                  ))}
                </select>
                <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                  {t('audioEventsPage.fieldFaceHint')}
                </div>
              </>
            )}
            <label style={captionStyle}>{t('audioEventsPage.fieldUser')}</label>
            <select
              className="input"
              value={enroll.userId}
              onChange={(e) => setEnroll({ ...enroll, userId: e.target.value })}
            >
              <option value="">{t('audioEventsPage.enrollNoUser')}</option>
              {users.map((u) => (
                <option key={u.id} value={u.id}>{u.username}</option>
              ))}
            </select>
            <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
              {t('audioEventsPage.fieldUserHint')}
            </div>
            <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
              <button className="btn btn-outline btn-sm" onClick={() => setEnroll(null)}>
                {t('audioEventsPage.cancel')}
              </button>
              <button
                className="btn btn-primary btn-sm"
                disabled={busy || !enroll.name.trim()}
                onClick={() => void saveEnroll()}
              >
                {t('audioEventsPage.enrollSave')}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
