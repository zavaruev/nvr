import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  AlertCircle,
  Bot,
  CheckCircle2,
  Loader2,
  MessageSquare,
  Mic,
  Save,
  Send,
  Volume2,
} from 'lucide-react'
import {
  speakAPI,
  telegramBotAPI,
  type TelegramBotSettings,
  type TelegramBotStatus,
  type TTSVoice,
} from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'

/**
 * Страница «Голосовое общение в Telegram».
 *
 * Здесь то, что относится к разговору, а не к тревогам: разрешать ли
 * вопросы, отвечать голосом или текстом, каким голосом и кому можно
 * спрашивать. Токен и чат остаются на странице уведомлений — бот работает
 * на том же токене, и заводить второй значило бы два чата для одного
 * разговора.
 *
 * Отдельная кнопка проверки проходит тот же путь, что и настоящий ответ:
 * при включённом голосовом ответе оператор получает голосовое сообщение,
 * и сразу слышит, как звучит голос, а не читает «отправлено успешно».
 */
export default function TelegramBotPage() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const { data, loading, refetch } = useAsync(() => telegramBotAPI.get(), [])

  const [draft, setDraft] = useState<TelegramBotSettings | null>(null)
  const [dirty, setDirty] = useState(false)
  const [saving, setSaving] = useState(false)
  const [testing, setTesting] = useState(false)
  const [voices, setVoices] = useState<TTSVoice[]>([])

  // Голоса берём у сервера, а не хардкодим: сервер отдаёт ровно те,
  // что умеет активный синтезатор (детектор знает только русские),
  // и список не расходится с озвучкой камер при смене провайдера.
  useEffect(() => {
    let alive = true
    speakAPI
      .voices()
      .then((res) => {
        if (alive) setVoices(res.data.voices ?? [])
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [])

  // Подписи русских голосов и random уже в локалях; остальные языки
  // показываем подписью сервера (en_0 (EN), KSS (KO), …).
  const voiceLabel = (v: TTSVoice): string => {
    const known = ['aidar', 'baya', 'kseniya', 'xenia', 'eugene', 'random']
    return known.includes(v.value) ? t(`telegramBot.voices.${v.value}`) : v.label
  }
  const voiceOptions: TTSVoice[] =
    voices.length > 0
      ? voices
      : (['aidar', 'baya', 'kseniya', 'xenia', 'eugene', 'random', 'en_0', 'en_1', 'ko_kss', 'zh_huayan']
          .map((value) => ({ value, label: value, gender: '' })))

  const status: TelegramBotStatus | null = data?.status ?? null

  useEffect(() => {
    // Загруженные настройки становятся черновиком только пока правок нет:
    // иначе обновление после сохранения затирало бы уже поправленное.
    if (data?.settings && !dirty) setDraft(data.settings)
  }, [data, dirty])

  const patch = (part: Partial<TelegramBotSettings>) => {
    setDraft((d) => (d ? { ...d, ...part } : d))
    setDirty(true)
  }

  const save = async () => {
    if (!draft) return
    setSaving(true)
    try {
      await telegramBotAPI.update({
        enabled: draft.enabled,
        voice_reply: draft.voice_reply,
        voice: draft.voice,
        allowed_chats: draft.allowed_chats,
        max_voice_seconds: draft.max_voice_seconds,
        history_limit: draft.history_limit,
        system_prompt: draft.system_prompt,
      })
      setDirty(false)
      success(t('telegramBot.saved'))
      // Состояние могло измениться (например, включили бота) — обновляем.
      refetch()
    } catch (e: any) {
      error(
        t('telegramBot.saveFailed') +
          (e?.response?.data?.error ? `: ${e.response.data.error}` : ''),
      )
    } finally {
      setSaving(false)
    }
  }

  const test = async () => {
    setTesting(true)
    try {
      const res = await telegramBotAPI.test()
      if (res.data.sent === 'voice') {
        success(t('telegramBot.testVoice', { chat: res.data.chat_id }))
      } else if (res.data.note) {
        success(t('telegramBot.testTextNote', { note: res.data.note }))
      } else {
        success(t('telegramBot.testText', { chat: res.data.chat_id }))
      }
    } catch (e: any) {
      error(
        t('telegramBot.testFailed') +
          (e?.response?.data?.error ? `: ${e.response.data.error}` : ''),
      )
    } finally {
      setTesting(false)
    }
  }

  if (loading && !draft) {
    return (
      <div className="page-header">
        <h1>{t('telegramBot.title')}</h1>
        <Loader2 className="spin" size={18} />
      </div>
    )
  }

  return (
    <div>
      <div className="page-header">
        <h1>{t('telegramBot.title')}</h1>
        <p>{t('telegramBot.subtitle')}</p>
      </div>

      <StatusCard status={status} />

      {draft && (
        <>
          <div className="card" style={{ marginTop: 20, padding: 20 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Bot size={16} />
              <strong style={{ fontSize: 14 }}>{t('telegramBot.masterTitle')}</strong>
            </div>
            <p
              style={{
                fontSize: 12,
                color: 'var(--text-secondary)',
                margin: '6px 0 12px',
              }}
            >
              {t('telegramBot.masterHint')}
            </p>

            <Toggle
              label={t('telegramBot.enabled')}
              hint={t('telegramBot.enabledHint')}
              checked={draft.enabled}
              onChange={(v) => patch({ enabled: v })}
            />
            <Toggle
              label={t('telegramBot.voiceReply')}
              hint={t('telegramBot.voiceReplyHint')}
              checked={draft.voice_reply}
              onChange={(v) => patch({ voice_reply: v })}
            />

            <label style={{ fontSize: 12, display: 'block', marginTop: 14 }}>
              {t('telegramBot.voice')}
              <select
                className="input"
                value={draft.voice}
                onChange={(e) => patch({ voice: e.target.value })}
                style={{ width: '100%', maxWidth: 280, marginTop: 4 }}
              >
                {voiceOptions.map((v) => (
                  <option key={v.value} value={v.value}>
                    {voiceLabel(v)}
                  </option>
                ))}
              </select>
              <span
                style={{
                  display: 'block',
                  color: 'var(--text-secondary)',
                  marginTop: 4,
                }}
              >
                {t('telegramBot.voiceHint')}
              </span>
            </label>
          </div>

          <div className="card" style={{ marginTop: 20, padding: 20 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <MessageSquare size={16} />
              <strong style={{ fontSize: 14 }}>{t('telegramBot.accessTitle')}</strong>
            </div>
            <p
              style={{
                fontSize: 12,
                color: 'var(--text-secondary)',
                margin: '6px 0 12px',
              }}
            >
              {t('telegramBot.accessHint')}
            </p>

            <label style={{ fontSize: 12, display: 'block', marginBottom: 14 }}>
              {t('telegramBot.allowedChats')}
              <input
                className="input"
                value={draft.allowed_chats}
                onChange={(e) => patch({ allowed_chats: e.target.value })}
                placeholder="-1001234567890, 987654321"
                style={{ width: '100%', marginTop: 4 }}
              />
              <span
                style={{
                  display: 'block',
                  color: 'var(--text-secondary)',
                  marginTop: 4,
                }}
              >
                {t('telegramBot.allowedChatsHint')}
              </span>
            </label>

            <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 14 }}>
              <label style={{ fontSize: 12 }}>
                {t('telegramBot.maxVoiceSeconds')}
                <input
                  className="input"
                  type="number"
                  min={10}
                  max={600}
                  value={draft.max_voice_seconds}
                  onChange={(e) =>
                    patch({ max_voice_seconds: Number(e.target.value) || 120 })
                  }
                  style={{ width: '100%', marginTop: 4 }}
                />
                <span
                  style={{
                    display: 'block',
                    color: 'var(--text-secondary)',
                    marginTop: 4,
                  }}
                >
                  {t('telegramBot.maxVoiceSecondsHint')}
                </span>
              </label>

              <label style={{ fontSize: 12 }}>
                {t('telegramBot.historyLimit')}
                <input
                  className="input"
                  type="number"
                  min={1}
                  max={50}
                  value={draft.history_limit}
                  onChange={(e) =>
                    patch({ history_limit: Number(e.target.value) || 8 })
                  }
                  style={{ width: '100%', marginTop: 4 }}
                />
                <span
                  style={{
                    display: 'block',
                    color: 'var(--text-secondary)',
                    marginTop: 4,
                  }}
                >
                  {t('telegramBot.historyLimitHint')}
                </span>
              </label>
            </div>
          </div>

          <div className="card" style={{ marginTop: 20, padding: 20 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
              <Mic size={16} />
              <strong style={{ fontSize: 14 }}>{t('telegramBot.promptTitle')}</strong>
            </div>
            <p
              style={{
                fontSize: 12,
                color: 'var(--text-secondary)',
                margin: '6px 0 12px',
              }}
            >
              {t('telegramBot.promptHint')}
            </p>
            <textarea
              className="input"
              value={draft.system_prompt}
              onChange={(e) => patch({ system_prompt: e.target.value })}
              placeholder={t('telegramBot.promptPlaceholder')}
              rows={4}
              style={{ width: '100%', resize: 'vertical', fontFamily: 'inherit' }}
            />
            <p
              style={{
                fontSize: 11,
                color: 'var(--text-secondary)',
                margin: '6px 0 0',
              }}
            >
              {t('telegramBot.promptNote')}
            </p>
          </div>

          <div
            style={{
              display: 'flex',
              gap: 10,
              marginTop: 20,
              alignItems: 'center',
              flexWrap: 'wrap',
            }}
          >
            <button className="btn btn-primary" onClick={save} disabled={saving || !dirty}>
              {saving ? <Loader2 className="spin" size={14} /> : <Save size={14} />}
              {t('common.save')}
            </button>
            <button className="btn btn-outline" onClick={test} disabled={testing}>
              {testing ? <Loader2 className="spin" size={14} /> : <Send size={14} />}
              {t('telegramBot.test')}
            </button>
            {dirty && (
              <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {t('telegramBot.unsaved')}
              </span>
            )}
          </div>
        </>
      )}
    </div>
  )
}

/** Карточка состояния: какому боту писать и работает ли связь. */
function StatusCard({ status }: { status: TelegramBotStatus | null }) {
  const { t } = useTranslation()

  if (!status) return null

  const tone = status.connected ? 'rgba(80,200,120,0.08)' : 'rgba(255,170,60,0.10)'

  return (
    <div className="card" style={{ padding: 20, background: tone }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
        {status.connected ? (
          <CheckCircle2 size={16} color="#4caf50" />
        ) : (
          <AlertCircle size={16} color="#ffa726" />
        )}
        <strong style={{ fontSize: 14 }}>
          {status.connected ? t('telegramBot.connected') : t('telegramBot.disconnected')}
        </strong>
      </div>

      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))',
          gap: 12,
          marginTop: 12,
          fontSize: 12,
        }}
      >
        <div>
          <div style={{ color: 'var(--text-secondary)' }}>{t('telegramBot.statusBot')}</div>
          <div style={{ marginTop: 2 }}>{status.bot || '—'}</div>
        </div>
        <div>
          <div style={{ color: 'var(--text-secondary)' }}>{t('telegramBot.statusChat')}</div>
          {/* data-secret — метка для снимков документации: chat_id это
              рабочие данные, на снимках он заменяется на «***». */}
          <div style={{ marginTop: 2 }} data-secret="chat">
            {status.chat_id || '—'}
          </div>
        </div>
        <div>
          <div style={{ color: 'var(--text-secondary)' }}>{t('telegramBot.statusVoice')}</div>
          <div
            style={{
              marginTop: 2,
              display: 'flex',
              alignItems: 'center',
              gap: 6,
            }}
          >
            <Volume2 size={13} />
            {status.voice ? t('telegramBot.voiceReady') : t('telegramBot.voiceOff')}
          </div>
        </div>
      </div>

      {status.error && (
        <p style={{ fontSize: 12, color: '#ffa726', margin: '12px 0 0' }}>
          {status.error}
        </p>
      )}
    </div>
  )
}

/** Переключатель с пояснением. */
function Toggle({
  label,
  hint,
  checked,
  onChange,
}: {
  label: string
  hint?: string
  checked: boolean
  onChange: (v: boolean) => void
}) {
  return (
    <div style={{ marginBottom: 10 }}>
      <label
        style={{
          display: 'flex',
          alignItems: 'center',
          gap: 8,
          fontSize: 13,
          cursor: 'pointer',
        }}
      >
        <input
          type="checkbox"
          checked={checked}
          onChange={(e) => onChange(e.target.checked)}
        />
        {label}
      </label>
      {hint && (
        <p
          style={{
            fontSize: 11,
            color: 'var(--text-secondary)',
            margin: '2px 0 0 24px',
          }}
        >
          {hint}
        </p>
      )}
    </div>
  )
}
