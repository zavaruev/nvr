import { useCallback, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Loader2, MessageCircle, Send } from 'lucide-react'
import { assistantAPI, type AssistantAnswer } from '../api/client'

/**
 * Вопросы по одной камере — прямо в её карточке.
 *
 * Зачем область камеры. Человек уже смотрит на эту камеру, и заставлять его
 * говорить «камера забор» — лишняя работа и лишняя ошибка: распознавание
 * речи путает названия («забор» → «замор»). С областью вопрос «что было за
 * час» звучит естественно и не требует ни одного имени.
 *
 * Почему готовые кнопки. Ответ на типовой вопрос не должен зависеть от
 * того, как человек сформулировал фразу. Кнопки дают одинаковый результат
 * всегда и отвечают быстрее — модели не нужно разбирать текст.
 *
 * Почему нет микрофона. Браузер даёт доступ к микрофону только по HTTPS
 * (или на localhost), а интерфейс открывают по http:// в локальной сети —
 * getUserMedia там просто не сработает. Голос остаётся в мобильном
 * приложении, где он уже работает.
 */

interface Props {
  cameraId: string
  cameraName: string
}

/** Готовые вопросы: ключи перевода и текст, который уходит на сервер. */
const QUICK_QUESTIONS: { key: string; text: string }[] = [
  { key: 'now', text: 'что сейчас на камере' },
  { key: 'hour', text: 'что было за час' },
  { key: 'car', text: 'последняя машина' },
  { key: 'person', text: 'кто приходил' },
  { key: 'video', text: 'покажи последнюю запись' },
]

export default function CameraAssistant({ cameraId, cameraName }: Props) {
  const { t } = useTranslation()
  const [question, setQuestion] = useState('')
  const [busy, setBusy] = useState(false)
  const [answer, setAnswer] = useState<AssistantAnswer | null>(null)
  const [asked, setAsked] = useState('')
  const [error, setError] = useState<string | null>(null)

  const ask = useCallback(
    async (text: string) => {
      const phrase = text.trim()
      if (!phrase || busy) return
      // Область камеры подставляем сами: это и есть смысл карточки.
      setBusy(true)
      setError(null)
      setAsked(phrase)
      try {
        const res = await assistantAPI.ask(phrase, cameraId)
        setAnswer(res.data)
      } catch (e: any) {
        setAnswer(null)
        setError(e?.response?.data?.error || t('cameraAssistant.failed'))
      } finally {
        setBusy(false)
      }
    },
    [busy, cameraId, t],
  )

  // Файл запрашивается отдельным адресом с токеном в query: тег <video> не
  // умеет передавать заголовок Authorization.
  const token = typeof localStorage !== 'undefined' ? localStorage.getItem('token') || '' : ''
  const media = answer?.media
  const mediaURL = media
    ? media.image_base64
      ? // Живой кадр приходит в самом ответе: в нём нет ни записи, ни события.
        `data:image/jpeg;base64,${media.image_base64}`
      : media.kind === 'video' && media.recording_id
        ? `/api/v1/assistant/media/recording/${media.recording_id}?token=${encodeURIComponent(token)}`
        : media.event_id
          ? `/api/v1/assistant/media/event/${media.event_id}?token=${encodeURIComponent(token)}`
          : ''
    : ''

  return (
    <div className="card" style={{ padding: 16, display: 'grid', gap: 12 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
        <MessageCircle size={18} />
        <strong style={{ fontSize: 15 }}>{t('cameraAssistant.title', { camera: cameraName })}</strong>
      </div>
      <p style={{ margin: 0, fontSize: 12, color: 'var(--text-secondary)' }}>
        {t('cameraAssistant.hint')}
      </p>

      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
        {QUICK_QUESTIONS.map((q) => (
          <button
            key={q.key}
            className="btn btn-outline btn-sm"
            disabled={busy}
            onClick={() => void ask(q.text)}
          >
            {t(`cameraAssistant.quick_${q.key}`)}
          </button>
        ))}
      </div>

      <div style={{ display: 'flex', gap: 8 }}>
        <input
          className="input"
          value={question}
          onChange={(e) => setQuestion(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') void ask(question)
          }}
          placeholder={t('cameraAssistant.placeholder')}
          disabled={busy}
        />
        <button
          className="btn btn-primary"
          disabled={busy || !question.trim()}
          onClick={() => void ask(question)}
        >
          {busy ? <Loader2 size={14} className="spin" /> : <Send size={14} />}
        </button>
      </div>

      {error && (
        <div style={{ fontSize: 13, color: 'var(--danger)' }}>{error}</div>
      )}

      {answer && (
        <div style={{ display: 'grid', gap: 8, borderTop: '1px solid var(--border)', paddingTop: 10 }}>
          <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{asked}</div>
          <div style={{ fontSize: 13, whiteSpace: 'pre-wrap' }}>{answer.text}</div>
          {mediaURL && (
            media?.kind === 'video' ? (
              <video
                src={mediaURL}
                controls
                style={{ width: '100%', maxHeight: 360, borderRadius: 6, background: '#000' }}
              />
            ) : (
              <img
                src={mediaURL}
                alt={media?.caption || ''}
                style={{ width: '100%', maxHeight: 360, borderRadius: 6, objectFit: 'contain', background: '#000' }}
              />
            )
          )}
        </div>
      )}
    </div>
  )
}
