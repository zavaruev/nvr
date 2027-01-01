import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  facesAPI, voicesAPI,
  type KnownFace, type VoicePrint,
} from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'
import {
  Plus, Trash2, Upload, Mic, Save, Loader2, RefreshCw, UserRound,
} from 'lucide-react'

/**
 * Каталог известных людей: настройки карточки и голосовой датасет.
 *
 * Раньше это жило в отдельном сервисе identity, и один человек описывался
 * в двух местах: карточка там, биометрия в движках. Теперь человек, лицо и
 * голос -- одна запись NVR, и все поля правятся на этом экране.
 */

/** Черновик карточки: одинаково для нового человека и правки. */
type Draft = {
  id: string | null
  name: string
  note: string
  honorific: string
  telegram_chat_ids: string
  tts_voice: string
  is_blocked: boolean
  enabled: boolean
}

const EMPTY: Draft = {
  id: null, name: '', note: '', honorific: '', telegram_chat_ids: '',
  tts_voice: '', is_blocked: false, enabled: true,
}

function draftOf(f: KnownFace): Draft {
  return {
    id: f.id,
    name: f.name,
    note: f.note || '',
    honorific: f.honorific || '',
    telegram_chat_ids: f.telegram_chat_ids || '',
    tts_voice: f.tts_voice || '',
    is_blocked: f.is_blocked,
    enabled: f.enabled,
  }
}

/** Голоса Silero, которые умеет синтезатор NVR. Список -- подсказка, не запрет. */
const TTS_VOICES = ['aidar', 'baya', 'kseniya', 'xenia', 'eugene']

function Field({ label, hint, children }: {
  label: string
  hint?: string
  children: React.ReactNode
}) {
  return (
    <div style={{ marginBottom: 14 }}>
      <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 4 }}>{label}</div>
      {children}
      {hint && (
        <div style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 4 }}>{hint}</div>
      )}
    </div>
  )
}

export default function PeoplePage() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const { data, loading, error: loadError, refetch } = useAsync(() => facesAPI.list(true), [])

  const [draft, setDraft] = useState<Draft | null>(null)
  const [saving, setSaving] = useState(false)
  const [voicePrints, setVoicePrints] = useState<VoicePrint[]>([])
  const [voiceFiles, setVoiceFiles] = useState<File[]>([])
  const [voiceBusy, setVoiceBusy] = useState(false)

  const people = data?.faces || []

  const patch = (fields: Partial<Draft>) =>
    setDraft((d) => (d ? { ...d, ...fields } : d))

  const loadVoices = async (faceID: string) => {
    try {
      // Единый справочник голосов: эталоны этого лица, включая
      // выключенные (all=true) — иначе выключенный эталон нечем включить.
      const reply = await voicesAPI.list({ all: true, faceId: faceID })
      setVoicePrints(reply.data.voices ?? [])
    } catch {
      // Человек без эталонов голоса -- норма, а не ошибка страницы.
      setVoicePrints([])
    }
  }

  const startNew = () => {
    setDraft({ ...EMPTY })
    setVoicePrints([])
    setVoiceFiles([])
  }

  const startEdit = (f: KnownFace) => {
    setDraft(draftOf(f))
    setVoiceFiles([])
    void loadVoices(f.id)
  }

  const save = async () => {
    if (!draft || !draft.name.trim()) {
      error(t('peoplePage.nameRequired'))
      return
    }
    setSaving(true)
    try {
      const payload = {
        name: draft.name.trim(),
        note: draft.note,
        honorific: draft.honorific,
        telegram_chat_ids: draft.telegram_chat_ids,
        tts_voice: draft.tts_voice,
        is_blocked: draft.is_blocked,
        enabled: draft.enabled,
      }
      if (draft.id) {
        const saved = await facesAPI.update(draft.id, payload)
        setDraft(draftOf(saved.data))
        success(t('peoplePage.saved'))
      } else {
        const created = await facesAPI.create(payload)
        setDraft(draftOf(created.data))
        success(t('peoplePage.created'))
      }
      await refetch()
    } catch {
      error(t('peoplePage.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const remove = async (f: KnownFace) => {
    if (!window.confirm(t('peoplePage.deleteConfirm', { name: f.name }))) return
    try {
      await facesAPI.delete(f.id)
      if (draft?.id === f.id) setDraft(null)
      success(t('peoplePage.deleted'))
      await refetch()
    } catch {
      error(t('peoplePage.deleteFailed'))
    }
  }

  const enrollVoice = async () => {
    if (!draft?.id || voiceFiles.length === 0) return
    setVoiceBusy(true)
    // Файлы уходят по одному и последовательно: create-from-audio
    // принимает один файл, а детектор считает вектор на каждый запрос —
    // параллельные запросы только встали бы в очередь на устройстве.
    let accepted = 0
    const reasons: string[] = []
    for (const file of voiceFiles) {
      try {
        await voicesAPI.fromAudio({
          file,
          name: draft.name.trim(),
          face_id: draft.id,
        })
        accepted += 1
      } catch (e: any) {
        // Причина отказа детектора (коротко/тихо/клиппинг) приходит в
        // error человекочитаемой — показываем её как есть.
        reasons.push(e?.response?.data?.error || t('peoplePage.voiceEnrollFailed'))
      }
    }
    setVoiceBusy(false)
    setVoiceFiles([])
    if (accepted > 0) {
      success(t('peoplePage.voiceAccepted', { accepted, rejected: reasons.length }))
    }
    if (reasons.length > 0) {
      error(reasons.join(' '))
    }
    await loadVoices(draft.id)
    await refetch()
  }

  const removeVoiceSample = async (sample: VoicePrint) => {
    if (!draft?.id) return
    try {
      await voicesAPI.remove(sample.id)
      success(t('peoplePage.voiceDeleted'))
      await loadVoices(draft.id)
      await refetch()
    } catch (e: any) {
      error(e?.response?.data?.error || t('peoplePage.voiceDeleteFailed'))
    }
  }

  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('peoplePage.title')}</h1>
          <p style={{ color: 'var(--text-secondary)', marginTop: 4 }}>
            {t('peoplePage.subtitle')}
          </p>
        </div>
        <div style={{ display: 'flex', gap: 8 }}>
          <button className="btn btn-outline btn-sm" onClick={() => refetch()}>
            <RefreshCw size={16} /> {t('peoplePage.refresh')}
          </button>
          <button className="btn btn-primary btn-sm" onClick={startNew}>
            <Plus size={16} /> {t('peoplePage.addPerson')}
          </button>
        </div>
      </div>

      <div style={{ display: 'grid', gridTemplateColumns: 'minmax(280px, 1fr) minmax(380px, 1.6fr)', gap: 16, alignItems: 'start' }}>
        {/* Список людей */}
        <div className="card" style={{ padding: 0 }}>
          {loading ? (
            <div style={{ padding: 32, textAlign: 'center', color: 'var(--text-secondary)' }}>
              <Loader2 size={22} className="spin" />
            </div>
          ) : loadError ? (
            <div style={{ padding: 20, color: 'var(--danger)' }}>
              {t('peoplePage.loadFailed', { error: loadError })}
            </div>
          ) : people.length === 0 ? (
            <div style={{ padding: 20, color: 'var(--text-secondary)' }}>
              {t('peoplePage.empty')}
            </div>
          ) : (
            people.map((f) => (
              <button
                key={f.id}
                onClick={() => startEdit(f)}
                style={{
                  display: 'flex', alignItems: 'center', gap: 10, width: '100%',
                  padding: '10px 14px', background: draft?.id === f.id ? 'var(--bg-hover, rgba(127,127,127,.12))' : 'none',
                  border: 'none', borderBottom: '1px solid var(--border)',
                  cursor: 'pointer', textAlign: 'left', color: 'inherit',
                }}
              >
                {f.photo_path ? (
                  <img
                    src={facesAPI.photoURL(f.id)}
                    alt=""
                    style={{ width: 36, height: 36, borderRadius: '50%', objectFit: 'cover' }}
                  />
                ) : (
                  <UserRound size={28} style={{ opacity: 0.6 }} />
                )}
                <span style={{ flex: 1 }}>
                  <span style={{ display: 'block', fontWeight: 600 }}>{f.name}</span>
                  <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {f.honorific || '--'}
                  </span>
                </span>
                <span className="badge" title={t('peoplePage.voiceTitle')}>
                  <Mic size={11} /> {f.voice_samples ?? 0}
                </span>
                {!f.enabled && <span className="badge">{t('peoplePage.disabled')}</span>}
                {f.is_blocked && (
                  <span className="badge" style={{ color: 'var(--danger)' }}>
                    {t('peoplePage.blocked')}
                  </span>
                )}
              </button>
            ))
          )}
        </div>

        {/* Карточка человека */}
        <div className="card">
          {!draft ? (
            <div style={{ padding: 20, color: 'var(--text-secondary)' }}>
              {t('peoplePage.pickPerson')}
            </div>
          ) : (
            <>
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 14 }}>
                <h2 style={{ margin: 0, fontSize: 16 }}>
                  {draft.id ? t('peoplePage.personSettings') : t('peoplePage.newPerson')}
                </h2>
                <div style={{ display: 'flex', gap: 8 }}>
                  {draft.id && (
                    <button
                      className="btn btn-outline btn-sm"
                      onClick={() => {
                        const f = people.find((p) => p.id === draft.id)
                        if (f) void remove(f)
                      }}
                    >
                      <Trash2 size={14} /> {t('peoplePage.delete')}
                    </button>
                  )}
                  <button className="btn btn-primary btn-sm" onClick={save} disabled={saving}>
                    {saving ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
                    {t('peoplePage.save')}
                  </button>
                </div>
              </div>

              <Field label={t('peoplePage.name')}>
                <input
                  className="input"
                  value={draft.name}
                  onChange={(e) => patch({ name: e.target.value })}
                  placeholder={t('peoplePage.namePlaceholder')}
                />
              </Field>

              <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 12 }}>
                <Field label={t('peoplePage.honorific')} hint={t('peoplePage.honorificHint')}>
                  <input
                    className="input"
                    value={draft.honorific}
                    onChange={(e) => patch({ honorific: e.target.value })}
                    placeholder={t('peoplePage.honorificPlaceholder')}
                  />
                </Field>
                <Field label={t('peoplePage.ttsVoice')} hint={t('peoplePage.ttsHint')}>
                  <input
                    className="input"
                    list="tts-voices"
                    value={draft.tts_voice}
                    onChange={(e) => patch({ tts_voice: e.target.value })}
                    placeholder={t('peoplePage.ttsPlaceholder')}
                  />
                  <datalist id="tts-voices">
                    {TTS_VOICES.map((v) => <option key={v} value={v} />)}
                  </datalist>
                </Field>
              </div>

              <Field label={t('peoplePage.telegram')} hint={t('peoplePage.telegramHint')}>
                <input
                  className="input"
                  value={draft.telegram_chat_ids}
                  onChange={(e) => patch({ telegram_chat_ids: e.target.value })}
                  placeholder="1620243752, 543867556"
                />
              </Field>

              <Field label={t('peoplePage.note')}>
                <input
                  className="input"
                  value={draft.note}
                  onChange={(e) => patch({ note: e.target.value })}
                />
              </Field>

              <div style={{ display: 'flex', gap: 20, marginBottom: 18 }}>
                <label style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 13 }}>
                  <input
                    type="checkbox"
                    checked={draft.enabled}
                    onChange={(e) => patch({ enabled: e.target.checked })}
                  />
                  {t('peoplePage.enabled')}
                </label>
                <label style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 13 }}>
                  <input
                    type="checkbox"
                    checked={draft.is_blocked}
                    onChange={(e) => patch({ is_blocked: e.target.checked })}
                  />
                  {t('peoplePage.blocked')}
                </label>
              </div>

              {/* Голосовой датасет */}
              <div style={{ borderTop: '1px solid var(--border)', paddingTop: 14 }}>
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 8 }}>
                  <div>
                    <div style={{ fontWeight: 600, fontSize: 13 }}>{t('peoplePage.voiceTitle')}</div>
                    <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                      {t('peoplePage.voiceHint', { count: voicePrints.length })}
                    </div>
                  </div>
                  <label htmlFor={`voice-${draft.id}`} className="btn btn-outline btn-sm" style={{ cursor: 'pointer' }}>
                    <Upload size={13} /> {t('peoplePage.voiceUpload')}
                  </label>
                  <input
                    id={`voice-${draft.id}`}
                    type="file"
                    accept="audio/*"
                    multiple
                    style={{ display: 'none' }}
                    onChange={(e) => setVoiceFiles(Array.from(e.target.files || []))}
                  />
                </div>

                {voiceFiles.length > 0 && (
                  <div style={{ display: 'flex', alignItems: 'center', gap: 10, marginBottom: 10 }}>
                    <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                      {t('peoplePage.voiceChosen', { count: voiceFiles.length })}
                    </span>
                    <button className="btn btn-primary btn-sm" onClick={enrollVoice} disabled={voiceBusy}>
                      {voiceBusy ? <Loader2 size={13} className="spin" /> : <Mic size={13} />}
                      {t('peoplePage.voiceEnroll')}
                    </button>
                  </div>
                )}

                {voicePrints.length === 0 ? (
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('peoplePage.voiceEmpty')}
                  </div>
                ) : (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    {voicePrints.map((s) => (
                      <div
                        key={s.id}
                        style={{
                          display: 'flex', alignItems: 'center', gap: 10, fontSize: 12,
                          padding: '6px 8px', borderRadius: 6, background: 'rgba(127,127,127,.06)',
                          opacity: s.enabled ? 1 : 0.55,
                        }}
                      >
                        <Mic size={13} />
                        <span style={{ color: 'var(--text-secondary)', flex: 1 }}>
                          {new Date(s.created_at).toLocaleString()}
                        </span>
                        <span style={{ color: 'var(--text-secondary)' }}>
                          {s.model || '—'}
                        </span>
                        <span style={{ color: 'var(--text-secondary)' }}>
                          {s.enabled ? t('peoplePage.enabled') : t('peoplePage.disabled')}
                        </span>
                        <button
                          className="btn btn-outline btn-sm"
                          title={t('peoplePage.voiceDelete')}
                          onClick={() => removeVoiceSample(s)}
                        >
                          <Trash2 size={12} />
                        </button>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  )
}
