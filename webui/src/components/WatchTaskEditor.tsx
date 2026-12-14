import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Loader2, Save, X } from 'lucide-react'
import {
  camerasAPI, type Camera, type WatchTask, type WatchTaskInput,
} from '../api/client'

/**
 * Форма задачи наблюдения: создание и правка.
 *
 * Раньше задачи заводились только словами — в помощнике мобильного
 * приложения и в боте. В браузере их было видно, но нельзя ни создать, ни
 * поправить: человек, у которого под рукой компьютер, шёл к телефону.
 *
 * Форма разделена на три смысловые части — «что искать», «куда сообщить»
 * и «когда». Одной длинной колонкой полей было непонятно, что озвучка —
 * это ещё один способ доставки, а не свойство задачи: люди правили фразу и
 * не понимали, почему голос звучит не на той камере.
 *
 * Почему карточка, а не модальное окно. Форма длинная, в модальном окне она
 * упирается в высоту экрана и требует внутренней прокрутки.
 */

/** Каналы доставки, которые умеет сервер. */
export const WATCH_CHANNELS = ['telegram', 'max', 'push', 'tts'] as const

/** Типы событий: из них складывается detection_kinds. */
const EVENT_KINDS = ['object', 'plate', 'face', 'line'] as const

/** Классы объектов из настроек детекции. */
const OBJECT_CLASSES = ['person', 'car', 'truck', 'bus', 'motorcycle', 'bicycle', 'dog', 'cat'] as const

interface Props {
  /** Существующая задача — правка, null — создание. */
  task: WatchTask | null
  onSaved: () => void
  onCancel: () => void
  /** Сохранить: пробрасывается наружу, чтобы страница показала тост. */
  onSubmit: (input: WatchTaskInput, id?: string) => Promise<void>
}

/** Пустая задача: значения по умолчанию для новой записи. */
function emptyInput(): WatchTaskInput {
  return {
    title: '',
    detection_kinds: ['object'],
    object_classes: [],
    camera_ids: [],
    match_types: [],
    person_names: [],
    plate_patterns: [],
    channels: ['push'],
    message_text: '',
    speak_text: '',
    speak_voice: '',
    speak_camera_ids: [],
    send_snapshot: true,
    send_clip: false,
    cooldown_minutes: 10,
    active: true,
    once: false,
    notify_from_min: null,
    notify_to_min: null,
  }
}

/** Минуты от полуночи → «ЧЧ:ММ» для input type=time. */
function minutesToTime(value: number | null | undefined): string {
  if (value === null || value === undefined || value < 0) return ''
  const h = Math.floor(value / 60)
  const m = value % 60
  return `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`
}

/** «ЧЧ:ММ» → минуты от полуночи; пустая строка — без ограничения. */
function timeToMinutes(value: string): number | null {
  if (!value) return null
  const [h, m] = value.split(':').map((x) => Number.parseInt(x, 10))
  if (Number.isNaN(h) || Number.isNaN(m)) return null
  return Math.max(0, Math.min(24 * 60 - 1, h * 60 + m))
}

/** Задача с сервера → данные формы. */
function fromTask(task: WatchTask): WatchTaskInput {
  return {
    title: task.title,
    detection_kinds: task.detection_kinds?.length ? task.detection_kinds : ['object'],
    object_classes: task.object_classes ?? [],
    camera_ids: task.camera_ids ?? [],
    match_types: task.match_types ?? [],
    person_names: task.person_names ?? [],
    plate_patterns: task.plate_patterns ?? [],
    channels: task.channels?.length ? task.channels : task.channel ? [task.channel] : [],
    message_text: task.message_text ?? '',
    speak_text: task.speak_text ?? '',
    speak_voice: task.speak_voice ?? '',
    speak_camera_ids: task.speak_camera_ids ?? [],
    send_snapshot: task.send_snapshot,
    send_clip: task.send_clip,
    cooldown_minutes: task.cooldown_minutes ?? 10,
    active: task.active,
    once: task.once ?? false,
    notify_from_min: task.notify_from_min ?? null,
    notify_to_min: task.notify_to_min ?? null,
  }
}

export default function WatchTaskEditor({ task, onSaved, onCancel, onSubmit }: Props) {
  const { t } = useTranslation()
  const [input, setInput] = useState<WatchTaskInput>(() => (task ? fromTask(task) : emptyInput()))
  const [cameras, setCameras] = useState<Camera[]>([])
  const [saving, setSaving] = useState(false)
  // Номер и имя вводятся строкой, а хранятся списком: человек пишет один
  // номер в одной строке, и превращать запятую в правило должен интерфейс.
  const [plate, setPlate] = useState(() => plateOrEmpty(task))
  const [person, setPerson] = useState(() => task?.person_names?.[0] ?? '')

  useEffect(() => {
    let alive = true
    void camerasAPI
      .list()
      .then((res) => {
        if (!alive) return
        // Ответ приходит массивом; обёртку {cameras} поддерживаем на случай,
        // если сервер вернёт её снова после правок.
        const raw = res.data as unknown
        const list = Array.isArray(raw) ? (raw as Camera[]) : ((raw as any)?.cameras ?? [])
        setCameras(list)
      })
      .catch(() => {
        // Список камер необязателен: без него задача создаётся «по всем
        // камерам», и это рабочее состояние, а не ошибка формы.
      })
    return () => {
      alive = false
    }
  }, [])

  const patch = (next: Partial<WatchTaskInput>) => setInput((prev) => ({ ...prev, ...next }))

  const toggleIn = (
    key: 'detection_kinds' | 'object_classes' | 'camera_ids' | 'channels' | 'speak_camera_ids',
    value: string,
  ) => {
    setInput((prev) => {
      const list = prev[key] as string[]
      const has = list.includes(value)
      return { ...prev, [key]: has ? list.filter((x) => x !== value) : [...list, value] }
    })
  }

  // Критерий «номер» держим одним правилом contains: режимы exact и region
  // нужны боту, а в форме человек пишет то, что помнит — часть номера.
  const platePatterns = useMemo<WatchTaskInput['plate_patterns']>(
    () => (plate.trim() ? [{ mode: 'contains', value: plate.trim() }] : []),
    [plate],
  )

  const speakOn = input.channels.includes('tts')

  const submit = async () => {
    const payload: WatchTaskInput = {
      ...input,
      title: input.title.trim(),
      person_names: person.trim() ? [person.trim()] : [],
      plate_patterns: platePatterns,
    }
    if (!payload.title) return
    setSaving(true)
    try {
      await onSubmit(payload, task?.id)
      onSaved()
    } finally {
      setSaving(false)
    }
  }

  const labelStyle = { fontSize: 12, color: 'var(--text-secondary)' } as const
  const fieldStyle = { display: 'grid', gap: 4 } as const
  const sectionStyle = {
    display: 'grid',
    gap: 12,
    paddingTop: 12,
    borderTop: '1px solid var(--border)',
  } as const
  const sectionTitle = { margin: 0, fontSize: 13, fontWeight: 600 } as const

  return (
    <div className="card" style={{ padding: 16, display: 'grid', gap: 14 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
        <h3 style={{ margin: 0, fontSize: 15 }}>
          {task ? t('watchTasksPage.editTitle') : t('watchTasksPage.createTitle')}
        </h3>
        <button className="btn btn-outline btn-sm" onClick={onCancel} type="button">
          <X size={14} />
        </button>
      </div>

      <label style={fieldStyle}>
        <span style={labelStyle}>{t('watchTasksPage.fieldTitle')}</span>
        <input
          className="input"
          value={input.title}
          onChange={(e) => patch({ title: e.target.value })}
          placeholder={t('watchTasksPage.fieldTitlePlaceholder')}
        />
      </label>

      {/* --- Что искать --- */}
      <div style={sectionStyle}>
        <h4 style={sectionTitle}>{t('watchTasksPage.sectionFind')}</h4>

        <div style={{ display: 'grid', gap: 4 }}>
          <span style={labelStyle}>{t('watchTasksPage.fieldKinds')}</span>
          <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap' }}>
            {EVENT_KINDS.map((kind) => (
              <label key={kind} style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
                <input
                  type="checkbox"
                  checked={input.detection_kinds.includes(kind)}
                  onChange={() => toggleIn('detection_kinds', kind)}
                />
                {t(`watchTasksPage.kind_${kind}`)}
              </label>
            ))}
          </div>
        </div>

        {input.detection_kinds.includes('object') && (
          <div style={{ display: 'grid', gap: 4 }}>
            <span style={labelStyle}>{t('watchTasksPage.fieldClasses')}</span>
            <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap' }}>
              {OBJECT_CLASSES.map((cls) => (
                <label key={cls} style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
                  <input
                    type="checkbox"
                    checked={input.object_classes.includes(cls)}
                    onChange={() => toggleIn('object_classes', cls)}
                  />
                  {t(`watchTasksPage.class_${cls}`)}
                </label>
              ))}
            </div>
            <span style={{ ...labelStyle, fontSize: 11 }}>{t('watchTasksPage.classesHint')}</span>
          </div>
        )}

        {input.detection_kinds.includes('plate') && (
          <label style={fieldStyle}>
            <span style={labelStyle}>{t('watchTasksPage.fieldPlate')}</span>
            <input
              className="input"
              value={plate}
              onChange={(e) => setPlate(e.target.value)}
              placeholder="132 / K136TK"
            />
          </label>
        )}

        {input.detection_kinds.includes('face') && (
          <label style={fieldStyle}>
            <span style={labelStyle}>{t('watchTasksPage.fieldPerson')}</span>
            <input
              className="input"
              value={person}
              onChange={(e) => setPerson(e.target.value)}
              placeholder={t('watchTasksPage.fieldPersonPlaceholder')}
            />
          </label>
        )}

        <div style={{ display: 'grid', gap: 4 }}>
          <span style={labelStyle}>{t('watchTasksPage.fieldCameras')}</span>
          <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', maxHeight: 150, overflowY: 'auto' }}>
            {cameras.map((cam) => (
              <label key={cam.id} style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
                <input
                  type="checkbox"
                  checked={input.camera_ids.includes(cam.id)}
                  onChange={() => toggleIn('camera_ids', cam.id)}
                />
                {cam.name}
              </label>
            ))}
          </div>
          <span style={{ ...labelStyle, fontSize: 11 }}>{t('watchTasksPage.camerasHint')}</span>
        </div>
      </div>

      {/* --- Куда сообщить --- */}
      <div style={sectionStyle}>
        <h4 style={sectionTitle}>{t('watchTasksPage.sectionNotify')}</h4>
        <div style={{ display: 'grid', gap: 8 }}>
          {WATCH_CHANNELS.map((ch) => (
            <label
              key={ch}
              style={{ display: 'flex', gap: 8, alignItems: 'flex-start', fontSize: 13 }}
            >
              <input
                type="checkbox"
                checked={input.channels.includes(ch)}
                onChange={() => toggleIn('channels', ch)}
                style={{ marginTop: 2 }}
              />
              <span>
                <span>{t(`watchTasksPage.channel_${ch}`)}</span>
                <span style={{ ...labelStyle, display: 'block' }}>
                  {t(`watchTasksPage.channelHint_${ch}`)}
                </span>
              </span>
            </label>
          ))}
        </div>

        {/* Настройки озвучки появляются только вместе с каналом: иначе
            непонятно, почему фраза задана, а голос молчит. */}
        {speakOn && (
          <div style={{ display: 'grid', gap: 8, paddingLeft: 24 }}>
            <label style={fieldStyle}>
              <span style={labelStyle}>{t('watchTasksPage.fieldSpeak')}</span>
              <input
                className="input"
                value={input.speak_text}
                onChange={(e) => patch({ speak_text: e.target.value })}
                placeholder={t('watchTasksPage.fieldSpeakPlaceholder')}
              />
            </label>
            <label style={fieldStyle}>
              <span style={labelStyle}>{t('watchTasksPage.fieldVoice')}</span>
              <input
                className="input"
                value={input.speak_voice}
                onChange={(e) => patch({ speak_voice: e.target.value })}
                placeholder={t('watchTasksPage.fieldVoicePlaceholder')}
              />
            </label>
            <div style={{ display: 'grid', gap: 4 }}>
              <span style={labelStyle}>{t('watchTasksPage.fieldSpeakCameras')}</span>
              <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', maxHeight: 130, overflowY: 'auto' }}>
                {cameras.map((cam) => (
                  <label key={cam.id} style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
                    <input
                      type="checkbox"
                      checked={input.speak_camera_ids.includes(cam.id)}
                      onChange={() => toggleIn('speak_camera_ids', cam.id)}
                    />
                    {cam.name}
                  </label>
                ))}
              </div>
              <span style={{ ...labelStyle, fontSize: 11 }}>{t('watchTasksPage.speakCamerasHint')}</span>
            </div>
          </div>
        )}

        <label style={fieldStyle}>
          <span style={labelStyle}>{t('watchTasksPage.fieldMessage')}</span>
          <textarea
            className="input"
            rows={2}
            value={input.message_text}
            onChange={(e) => patch({ message_text: e.target.value })}
            placeholder={t('watchTasksPage.fieldMessagePlaceholder')}
          />
          <span style={{ ...labelStyle, fontSize: 11 }}>{t('watchTasksPage.messageHint')}</span>
        </label>

        <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
          <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
            <input
              type="checkbox"
              checked={input.send_snapshot}
              onChange={(e) => patch({ send_snapshot: e.target.checked })}
            />
            {t('watchTasksPage.fieldSnapshot')}
          </label>
          <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
            <input
              type="checkbox"
              checked={input.send_clip}
              onChange={(e) => patch({ send_clip: e.target.checked })}
            />
            {t('watchTasksPage.fieldClip')}
          </label>
        </div>
      </div>

      {/* --- Когда --- */}
      <div style={sectionStyle}>
        <h4 style={sectionTitle}>{t('watchTasksPage.sectionWhen')}</h4>
        <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr 1fr', gap: 10 }}>
          <label style={fieldStyle}>
            <span style={labelStyle}>{t('watchTasksPage.fieldFrom')}</span>
            <input
              className="input"
              type="time"
              value={minutesToTime(input.notify_from_min)}
              onChange={(e) => patch({ notify_from_min: timeToMinutes(e.target.value) })}
            />
          </label>
          <label style={fieldStyle}>
            <span style={labelStyle}>{t('watchTasksPage.fieldTo')}</span>
            <input
              className="input"
              type="time"
              value={minutesToTime(input.notify_to_min)}
              onChange={(e) => patch({ notify_to_min: timeToMinutes(e.target.value) })}
            />
          </label>
          <label style={fieldStyle}>
            <span style={labelStyle}>{t('watchTasksPage.fieldCooldown')}</span>
            <input
              className="input"
              type="number"
              min={0}
              value={input.cooldown_minutes}
              onChange={(e) => patch({ cooldown_minutes: Number(e.target.value) || 0 })}
            />
          </label>
        </div>
        <span style={{ ...labelStyle, fontSize: 11 }}>{t('watchTasksPage.scheduleHint')}</span>

        <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
          <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
            <input
              type="checkbox"
              checked={input.active}
              onChange={(e) => patch({ active: e.target.checked })}
            />
            {t('watchTasksPage.fieldActive')}
          </label>
          <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
            <input
              type="checkbox"
              checked={input.once}
              onChange={(e) => patch({ once: e.target.checked })}
            />
            {t('watchTasksPage.fieldOnce')}
          </label>
        </div>
      </div>

      <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
        <button className="btn btn-outline" onClick={onCancel} type="button">
          {t('watchTasksPage.cancel')}
        </button>
        <button
          className="btn btn-primary"
          onClick={() => void submit()}
          disabled={saving || !input.title.trim() || input.channels.length === 0}
        >
          {saving ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
          {t('watchTasksPage.save')}
        </button>
      </div>
    </div>
  )
}

/** Первое правило номера в виде строки: в форме достаточно одного. */
function plateOrEmpty(task: WatchTask | null): string {
  const first = task?.plate_patterns?.[0]?.value
  return first ?? ''
}
