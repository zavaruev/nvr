import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  BellRing, ChevronDown, ChevronUp, History, Loader2, Megaphone, Pencil, Plus, Power, Trash2,
} from 'lucide-react'
import { watchAPI, type WatchHit, type WatchTask, type WatchTaskInput } from '../api/client'
import WatchTaskEditor from '../components/WatchTaskEditor'
import { useToast } from '../context/ToastContext'

/**
 * Задачи наблюдения и история их срабатываний.
 *
 * Задачи создаются словами в помощнике, боте или приложении — здесь их
 * видно и можно выключить, удалить и посмотреть, что именно они поймали.
 * Без журнала строка «срабатывала 12 раз» ничего не доказывает: человек не
 * может понять, ловит задача нужное или срабатывает на похожие номера.
 */
export default function WatchTasksPage() {
  const { t } = useTranslation()
  const { success, error } = useToast()

  const [tasks, setTasks] = useState<WatchTask[]>([])
  const [loading, setLoading] = useState(true)
  const [busyId, setBusyId] = useState<string | null>(null)

  // История раскрытой задачи. Держим отдельно от списка: одновременно
  // открыт журнал только у одной задачи, иначе страница превращается
  // в нечитаемую ленту.
  const [openId, setOpenId] = useState<string | null>(null)
  const [hits, setHits] = useState<WatchHit[]>([])
  const [hitsLoading, setHitsLoading] = useState(false)
  const [hasMore, setHasMore] = useState(false)

  // Озвучка задачи: какая задача редактируется и черновик фразы.
  // Черновик отдельно от задачи, иначе каждый символ уходил бы на сервер.
  const [speakId, setSpeakId] = useState<string | null>(null)
  const [speakDraft, setSpeakDraft] = useState('')

  // Форма: null — закрыта, 'new' — создание, иначе — правка этой задачи.
  // Строка, а не объект: после сохранения задача перечитывается списком, и
  // держать копию в форме значило бы показывать устаревшие поля.
  const [editorFor, setEditorFor] = useState<string | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const res = await watchAPI.list()
      setTasks(res.data.tasks ?? [])
    } catch (e: any) {
      error(e?.response?.data?.error || t('watchTasksPage.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [error, t])

  useEffect(() => {
    void load()
  }, [load])

  const loadHits = useCallback(
    async (id: string, before?: string) => {
      setHitsLoading(true)
      try {
        const res = await watchAPI.hits(id, { limit: 50, before })
        const items = res.data.hits ?? []
        setHits((prev) => (before ? [...prev, ...items] : items))
        setHasMore(items.length >= 50)
      } catch (e: any) {
        error(e?.response?.data?.error || t('watchTasksPage.hitsFailed'))
      } finally {
        setHitsLoading(false)
      }
    },
    [error, t],
  )

  const toggleHits = useCallback(
    (task: WatchTask) => {
      if (openId === task.id) {
        setOpenId(null)
        setHits([])
        return
      }
      setOpenId(task.id)
      setHits([])
      void loadHits(task.id)
    },
    [loadHits, openId],
  )

  const toggleActive = useCallback(
    async (task: WatchTask) => {
      if (busyId) return
      setBusyId(task.id)
      try {
        await watchAPI.setActive(task.id, !task.active)
        // Меняем на месте: ответ уже подтвердил изменение, а перечитывание
        // списка мигает страницей и сбрасывает раскрытую историю.
        setTasks((prev) =>
          prev.map((item) =>
            item.id === task.id ? { ...item, active: !task.active } : item,
          ),
        )
      } catch (e: any) {
        error(e?.response?.data?.error || t('watchTasksPage.updateFailed'))
      } finally {
        setBusyId(null)
      }
    },
    [busyId, error, t],
  )

  const remove = useCallback(
    async (task: WatchTask) => {
      if (busyId) return
      if (!window.confirm(t('watchTasksPage.deleteBody'))) {
        return
      }
      setBusyId(task.id)
      try {
        await watchAPI.remove(task.id)
        setTasks((prev) => prev.filter((item) => item.id !== task.id))
        if (openId === task.id) {
          setOpenId(null)
          setHits([])
        }
        success(t('watchTasksPage.deleted'))
      } catch (e: any) {
        error(e?.response?.data?.error || t('watchTasksPage.deleteFailed'))
      } finally {
        setBusyId(null)
      }
    },
    [busyId, error, openId, success, t],
  )

  // Открывает редактор фразы для задачи: сразу подставляем сохранённый
  // текст, чтобы правка была изменением, а не набором с нуля.
  const openSpeak = useCallback((task: WatchTask) => {
    if (speakId === task.id) {
      setSpeakId(null)
      return
    }
    setSpeakId(task.id)
    setSpeakDraft(task.speak_text ?? '')
  }, [speakId])

  const saveSpeak = useCallback(
    async (task: WatchTask) => {
      setBusyId(task.id)
      try {
        // Голос не передаём: страница меняет только фразу, а выбранный
        // ранее голос должен остаться как был.
        await watchAPI.setSpeak(task.id, speakDraft.trim())
        setTasks((prev) =>
          prev.map((item) =>
            item.id === task.id ? { ...item, speak_text: speakDraft.trim() } : item,
          ),
        )
        success(t('watchTasksPage.speakSaved'))
        setSpeakId(null)
      } catch (e: any) {
        error(e?.response?.data?.error || t('watchTasksPage.updateFailed'))
      } finally {
        setBusyId(null)
      }
    },
    [error, speakDraft, success, t],
  )

  // Сохранение формы: одна функция на создание и правку.
  //
  // После успеха список перечитывается, а не правится на месте: сервер сам
  // подставляет адресата приложения и нормализует каналы, и повторять это
  // в интерфейсе — значит завести вторую версию правил.
  const saveTask = useCallback(
    async (input: WatchTaskInput, id?: string) => {
      try {
        if (id) {
          await watchAPI.update(id, input)
          success(t('watchTasksPage.saved'))
        } else {
          await watchAPI.create(input)
          success(t('watchTasksPage.created'))
        }
        await load()
      } catch (e: any) {
        error(e?.response?.data?.error || t('watchTasksPage.saveFailed'))
        throw e
      }
    },
    [error, load, success, t],
  )

  return (
    <div>
      <div className="page-header">
        <div>
          <h1 style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <BellRing size={22} />
            {t('watchTasksPage.title')}
          </h1>
          <p>{t('watchTasksPage.subtitle')}</p>
        </div>
        <button
          className="btn btn-primary"
          onClick={() => setEditorFor(editorFor === 'new' ? null : 'new')}
        >
          <Plus size={16} />
          {t('watchTasksPage.create')}
        </button>
      </div>

      {editorFor === 'new' && (
        <div style={{ marginBottom: 12 }}>
          <WatchTaskEditor
            task={null}
            onSaved={() => setEditorFor(null)}
            onCancel={() => setEditorFor(null)}
            onSubmit={saveTask}
          />
        </div>
      )}

      {loading ? (
        <div style={{ display: 'flex', justifyContent: 'center', padding: 40 }}>
          <Loader2 size={22} className="spin" />
        </div>
      ) : tasks.length === 0 ? (
        <div className="card" style={{ padding: 24, color: 'var(--text-secondary)' }}>
          {t('watchTasksPage.empty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          {tasks.map((task) => {
            const open = openId === task.id
            const busy = busyId === task.id
            return (
              <div key={task.id} className="card" style={{ padding: 16 }}>
                <div style={{ display: 'flex', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
                  <div style={{ flex: 1, minWidth: 240 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                      <strong style={{ fontSize: 15 }}>{task.title}</strong>
                      <span
                        style={{
                          fontSize: 11,
                          padding: '2px 8px',
                          borderRadius: 10,
                          background: task.active ? 'rgba(80,200,120,0.15)' : 'rgba(150,150,150,0.15)',
                          color: task.active ? 'var(--success)' : 'var(--text-secondary)',
                        }}
                      >
                        {task.active ? t('watchTasksPage.active') : t('watchTasksPage.paused')}
                      </span>
                    </div>
                    {task.source_text && (
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                        «{task.source_text}»
                      </div>
                    )}
                    <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 6 }}>
                      {describeCriteria(task, t)}
                    </div>
                    <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 2 }}>
                      {describeDelivery(task, t)}
                    </div>
                    <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                      {t('watchTasksPage.meta', {
                        count: task.triggered_count,
                        when: task.last_triggered_at
                          ? formatWhen(task.last_triggered_at)
                          : t('watchTasksPage.never'),
                      })}
                      {task.expires_at
                        ? ` · ${t('watchTasksPage.until', { when: formatWhen(task.expires_at) })}`
                        : ''}
                      {task.once ? ` · ${t('watchTasksPage.once')}` : ''}
                    </div>
                  </div>

                  <div style={{ display: 'flex', gap: 8, alignItems: 'flex-start', flexWrap: 'wrap' }}>
                    <button
                      className="btn btn-outline btn-sm"
                      onClick={() => toggleHits(task)}
                    >
                      <History size={14} />
                      {open ? t('watchTasksPage.hideHistory') : t('watchTasksPage.showHistory')}
                      {open ? <ChevronUp size={14} /> : <ChevronDown size={14} />}
                    </button>
                    <button
                      className="btn btn-outline btn-sm"
                      onClick={() => openSpeak(task)}
                      // Подсвечиваем кнопку, когда фраза уже есть: иначе
                      // непонятно, что задача будет говорить при срабатывании.
                      style={task.speak_text ? { color: 'var(--success)' } : undefined}
                    >
                      <Megaphone size={14} />
                      {t('watchTasksPage.speak')}
                    </button>
                    <button
                      className="btn btn-outline btn-sm"
                      onClick={() => setEditorFor(editorFor === task.id ? null : task.id)}
                    >
                      <Pencil size={14} />
                      {t('watchTasksPage.edit')}
                    </button>
                    <button
                      className="btn btn-outline btn-sm"
                      disabled={busy}
                      onClick={() => void toggleActive(task)}
                    >
                      {busy ? <Loader2 size={14} className="spin" /> : <Power size={14} />}
                      {task.active ? t('watchTasksPage.disable') : t('watchTasksPage.enable')}
                    </button>
                    <button
                      className="btn btn-outline btn-sm"
                      disabled={busy}
                      onClick={() => void remove(task)}
                      style={{ color: 'var(--danger)' }}
                    >
                      <Trash2 size={14} />
                      {t('watchTasksPage.delete')}
                    </button>
                  </div>
                </div>

                {editorFor === task.id && (
                  <div style={{ marginTop: 12 }}>
                    <WatchTaskEditor
                      task={task}
                      onSaved={() => setEditorFor(null)}
                      onCancel={() => setEditorFor(null)}
                      onSubmit={saveTask}
                    />
                  </div>
                )}

                {speakId === task.id && (
                  <div style={{ marginTop: 12, paddingTop: 12, borderTop: '1px solid var(--border)' }}>
                    <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
                      {t('watchTasksPage.speakHint')}
                    </div>
                    <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                      <input
                        className="input"
                        value={speakDraft}
                        onChange={(e) => setSpeakDraft(e.target.value)}
                        maxLength={300}
                        placeholder={t('watchTasksPage.speakPlaceholder')}
                        style={{ flex: 1, minWidth: 260, fontSize: 13 }}
                      />
                      <button
                        className="btn btn-primary btn-sm"
                        disabled={busy}
                        onClick={() => void saveSpeak(task)}
                      >
                        {busy ? <Loader2 size={14} className="spin" /> : null}
                        {t('watchTasksPage.speakSave')}
                      </button>
                    </div>
                    {task.speak_text && (
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 6 }}>
                        {t('watchTasksPage.speakClearHint')}
                      </div>
                    )}
                  </div>
                )}

                {open && (
                  <div style={{ marginTop: 14, borderTop: '1px solid var(--border)', paddingTop: 12 }}>
                    {hitsLoading && hits.length === 0 ? (
                      <div style={{ display: 'flex', justifyContent: 'center', padding: 16 }}>
                        <Loader2 size={18} className="spin" />
                      </div>
                    ) : hits.length === 0 ? (
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                        {/* Пустой журнал при ненулевом счётчике — не ошибка:
                            история стала записываться позже, и старые
                            срабатывания восстановить неоткуда. Без этого
                            пояснения страница противоречит сама себе. */}
                        {task.triggered_count > 0
                          ? t('watchTasksPage.hitsEmptyLegacy', { count: task.triggered_count })
                          : t('watchTasksPage.hitsEmpty')}
                      </div>
                    ) : (
                      <>
                        {hits.map((hit) => (
                          <div
                            key={hit.id}
                            style={{
                              display: 'flex',
                              gap: 12,
                              alignItems: 'baseline',
                              padding: '6px 0',
                              borderBottom: '1px solid var(--border)',
                              fontSize: 13,
                            }}
                          >
                            <span style={{ color: 'var(--text-secondary)', minWidth: 150, fontSize: 12 }}>
                              {formatWhen(hit.occurred_at)}
                            </span>
                            <span style={{ flex: 1 }}>{describeHit(hit)}</span>
                            {hit.suppressed_count > 0 && (
                              <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                                {t('watchTasksPage.suppressed', { count: hit.suppressed_count })}
                              </span>
                            )}
                          </div>
                        ))}
                        {hasMore && (
                          <button
                            className="btn btn-outline btn-sm"
                            style={{ marginTop: 10 }}
                            disabled={hitsLoading}
                            onClick={() => {
                              const last = hits[hits.length - 1]
                              if (last) void loadHits(task.id, last.occurred_at)
                            }}
                          >
                            {hitsLoading ? <Loader2 size={14} className="spin" /> : null}
                            {t('watchTasksPage.more')}
                          </button>
                        )}
                      </>
                    )}
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}

/** Коротко перечисляет критерии задачи: по чему она срабатывает. */
function describeCriteria(
  task: WatchTask,
  t: (key: string, opts?: { defaultValue?: string }) => string,
): string {
  const parts: string[] = []
  for (const kind of task.detection_kinds ?? []) {
    // «объект» не выводим: это значение по умолчанию, и оно только
    // загромождает строку. Линия и лицо — наоборот, главное в задаче.
    if (kind && kind !== 'object') parts.push(t(`watchTasksPage.kind_${kind}`))
  }
  for (const p of task.plate_patterns ?? []) {
    if (p.value) parts.push(`№ ${p.value}`)
  }
  for (const name of task.person_names ?? []) {
    if (name) parts.push(name)
  }
  if ((task.match_types ?? []).includes('unknown')) parts.push('?')
  for (const cls of task.object_classes ?? []) {
    // Класс берётся из настроек детекции латиницей; в списке показываем
    // перевод, а если такого класса нет в словаре — как есть.
    if (cls) parts.push(t(`watchTasksPage.class_${cls}`, { defaultValue: cls }))
  }
  for (const color of task.colors ?? []) {
    if (color) parts.push(color)
  }
  return parts.length > 0 ? parts.join(', ') : '—'
}

/**
 * Строка «куда и когда сообщать».
 *
 * Без неё в списке видно только критерии, и человек не понимает, почему
 * уведомление не пришло ночью: расписание было задано в форме.
 */
function describeDelivery(
  task: WatchTask,
  t: (key: string, opts?: { defaultValue?: string }) => string,
): string {
  const channels = task.channels?.length ? task.channels : task.channel ? [task.channel] : []
  // Каналы переводим: «tts» в списке читается как опечатка, а не как
  // «озвучка на камере».
  const parts = [
    channels.map((ch) => t(`watchTasksPage.channel_${ch}`, { defaultValue: ch })).join(', ') || '—',
  ]
  const from = minutesToClock(task.notify_from_min)
  const to = minutesToClock(task.notify_to_min)
  if (from || to) {
    parts.push(`${from || '00:00'}–${to || '24:00'}`)
  }
  return parts.join(' · ')
}

/** Минуты от полуночи → «ЧЧ:ММ». */
function minutesToClock(value: number | null | undefined): string {
  if (value === null || value === undefined || value < 0) return ''
  const h = Math.floor(value / 60)
  const m = value % 60
  return `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`
}

/** Строка о том, что именно совпало в этом срабатывании. */
function describeHit(hit: WatchHit): string {
  const parts: string[] = []
  if (hit.detail) parts.push(hit.detail)
  else if (hit.matched_name) parts.push(hit.matched_name)
  else if (hit.object_class) parts.push(hit.object_class)
  if (hit.camera_name) parts.push(hit.camera_name)
  return parts.join(' · ') || '—'
}

/** Дата по-человечески; некорректную строку показываем как есть. */
function formatWhen(iso: string): string {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) {
    return iso
  }
  return date.toLocaleString()
}
