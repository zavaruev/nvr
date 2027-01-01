import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  Plus, Trash2, Loader2, Save, Zap, Lock, Globe, Bell, Volume2, Film, Home, History, X,
} from 'lucide-react'
import {
  acsAPI, archiveAPI, camerasAPI, facesAPI, homeAssistantAPI, securityRulesAPI, usersAPI,
  type ACSController, type Camera as CameraInfo, type HomeAssistantEntity,
  type SecurityRule, type SecurityRuleHit, type SecurityRuleReject,
} from '../api/client'
import { useToast } from '../context/ToastContext'
import { usePermissions } from '../context/PermissionsContext'
import { formatWhen } from '../utils/formatWhen'

// Цвета, которые присылает детектор цвета и модель атрибутов машины
// (metadata.color и metadata.vehicle_color). Список фиксированный: это
// словарь детектора, а не свободный текст, и опечатка в поле не должна
// молча отключать сценарий.
const COLORS = [
  'white', 'black', 'grey', 'silver', 'blue', 'red', 'green',
  'yellow', 'brown', 'orange', 'pink', 'purple', 'cyan',
]

// Дни недели в том же порядке, что и в Go: 0 = воскресенье.
const DAYS: { n: number; key: string }[] = [
  { n: 1, key: 'mon' }, { n: 2, key: 'tue' }, { n: 3, key: 'wed' },
  { n: 4, key: 'thu' }, { n: 5, key: 'fri' }, { n: 6, key: 'sat' },
  { n: 0, key: 'sun' },
]

// Результат справочника в том же виде, как его пишет сервер: есть в базе,
// нет в базе, заблокирован. Порядок — от частого к редкому.
const MATCH_TYPES = ['known', 'unknown', 'blocked']

// Направления пересечения линии камеры так, как их пишет детектор.
const DIRECTIONS = ['forward', 'backward']

// Действия, которые имеет смысл для домена Home Assistant: у ворот (cover)
// «включить» — это открыть, у кнопки — нажать, у сценария — запустить.
function haActions(domain: string): { value: string; key: string }[] {
  switch (domain) {
    case 'cover':
      return [
        { value: 'open', key: 'haActionOpen' },
        { value: 'close', key: 'haActionClose' },
        { value: 'stop', key: 'haActionStop' },
      ]
    case 'button':
      return [{ value: 'press', key: 'haActionPress' }]
    case 'script':
    case 'scene':
      return [{ value: 'run', key: 'haActionRun' }]
    default:
      return [
        { value: 'turn_on', key: 'haActionOn' },
        { value: 'turn_off', key: 'haActionOff' },
        { value: 'toggle', key: 'haActionToggle' },
      ]
  }
}

/**
 * Страница «Сценарии»: когда распознан номер (или машина, или событие) —
 * что сделать.
 *
 * Сценарий — то же правило охраны (одна и та же таблица и API), но
 * показан иначе: не «условия охраны», а понятная цепочка «когда → что
 * сделать». Например: «белая машина с номером на 217 приезжает днём →
 * открыть ворота» или «номер А123ВС77 → запрос в Home Assistant».
 *
 * Отдельная страница, а не карточка в «Охране»: искать сценарии в разделе
 * про тревоги оператор не стал, а сценарии нужны каждый день и не связаны
 * с режимом «на охране».
 */
export default function ScenariosPage() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const { can } = usePermissions()
  const canManage = can('security.manage')

  const [items, setItems] = useState<SecurityRule[]>([])
  const [cameras, setCameras] = useState<CameraInfo[]>([])
  const [controllers, setControllers] = useState<ACSController[]>([])
  // Пользователи сервера — для условия «номер привязан к пользователю» и
  // для подписи уже выбранных. Список может быть пустым: право на него
  // (users.manage) есть не у всех, кто правит сценарии. Тогда условие
  // просто не предлагается, а сохранённое значение остаётся как было.
  const [users, setUsers] = useState<{ id: string; username: string }[]>([])
  // Лица из справочника «Распознавания» — для условия «конкретное лицо».
  // Список может не прийти (нет прав или справочник пуст): тогда условие
  // по лицам просто не предлагается, а сохранённое остаётся как было.
  const [faces, setFaces] = useState<{ id: string; name: string }[]>([])
  const [doors, setDoors] = useState<{ id: string; name: string }[]>([])
  const [draft, setDraft] = useState<SecurityRule | null>(null)
  const [headersText, setHeadersText] = useState('')
  const [busy, setBusy] = useState(false)
  const [loading, setLoading] = useState(true)
  // История сработок правила: когда, по какому кадру и с какой уверенностью.
  // Нужна разбором «почему в 12:58 открылась калитка и кто был в кадре» — по
  // одному счётчику срабатываний на этот вопрос не ответить.
  const [hitsRule, setHitsRule] = useState<SecurityRule | null>(null)
  const [hits, setHits] = useState<SecurityRuleHit[]>([])
  const [hitsLoading, setHitsLoading] = useState(false)
  // Пропуски: события подходили сценарию, но не прошли порог или паузу.
  // Нужны на вопрос «лицо распознали, почему сценарий не сработал».
  const [rejects, setRejects] = useState<SecurityRuleReject[]>([])

  // Home Assistant: адрес и токен для действий сценария, и список его
  // сущностей (реле ворот, кнопки) для выбора. Связь необязательна: без
  // неё сценарии работают как раньше (СКУД, HTTP, уведомления).
  const [haUrl, setHaUrl] = useState('')
  const [haToken, setHaToken] = useState('')
  const [haHasToken, setHaHasToken] = useState(false)
  const [haBusy, setHaBusy] = useState(false)
  const [haEntities, setHaEntities] = useState<HomeAssistantEntity[]>([])
  // Поиск по списку сущностей Home Assistant: их сотни (реле, свет, кнопки),
  // и в обычном выпадающем списке нужное реле не найти: браузер ищет только
  // по началу подписи, а подпись — русское имя вроде «Vorotaotkatnue».
  const [haQuery, setHaQuery] = useState('')
  const canSettings = can('settings.manage')

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const [rules, cams, ctrls, people, knownFaces] = await Promise.all([
        securityRulesAPI.list(),
        camerasAPI.list().catch(() => ({ data: [] as CameraInfo[] })),
        acsAPI.listControllers().catch(() => ({ data: [] as ACSController[] })),
        usersAPI.list().catch(() => ({ data: [] as { id: string; username: string }[] })),
        facesAPI.list().catch(() => ({ data: { faces: [] as { id: string; name: string }[] } })),
      ])
      setItems(rules.data.rules ?? [])
      setCameras(cams.data ?? [])
      setControllers(ctrls.data ?? [])
      setUsers((people.data ?? []).map((u) => ({ id: u.id, username: u.username })))
      setFaces((knownFaces.data?.faces ?? []).map((f) => ({ id: f.id, name: f.name })))
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [error, t])

  // Настройки и сущности Home Assistant грузим отдельно: их недоступность
  // (сервер HA выключен, интеграция ещё не настроена) не должна мешать
  // списку сценариев.
  const loadHA = useCallback(async () => {
    try {
      const res = await homeAssistantAPI.get()
      setHaUrl(res.data.url || '')
      setHaHasToken(Boolean(res.data.has_token))
      if (res.data.configured) {
        const ent = await homeAssistantAPI.entities()
        setHaEntities(ent.data.entities ?? [])
      } else {
        setHaEntities([])
      }
    } catch {
      // Связь с HA необязательна — просто не показываем список.
    }
  }, [])

  useEffect(() => { void loadHA() }, [loadHA])

  const saveHA = async () => {
    setHaBusy(true)
    try {
      await homeAssistantAPI.save(haUrl.trim(), haToken.trim())
      setHaToken('')
      setHaHasToken(true)
      success(t('scenariosPage.haSaved'))
      await loadHA()
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.haSaveFailed'))
    } finally {
      setHaBusy(false)
    }
  }

  const testHA = async () => {
    setHaBusy(true)
    try {
      const res = await homeAssistantAPI.test(haUrl.trim(), haToken.trim())
      success(t('scenariosPage.haTestOk', { count: res.data.entities }))
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.haTestFailed'))
    } finally {
      setHaBusy(false)
    }
  }

  useEffect(() => { void load() }, [load])

  // Двери выбранного контроллера: у каждого вендора своя нумерация.
  const doorControllerID = draft?.actions.open_door?.controller_id || ''
  useEffect(() => {
    if (!doorControllerID) {
      setDoors([])
      return
    }
    acsAPI.listDoors(doorControllerID)
      .then((res) => setDoors(res.data ?? []))
      .catch(() => setDoors([]))
  }, [doorControllerID])

  const empty = (): SecurityRule => ({
    id: '', name: '', mode_codes: [], zone_ids: [], source: 'detection',
    object_classes: [], match_types: [],
    plate_patterns: [], speech_patterns: [], require_face_sec: 0,
    plate_cooldown_sec: 60, any_mode: true,
    camera_ids: [], colors: [], directions: [], user_ids: [], face_ids: [],
    min_similarity: 0, min_confidence: 0,
    min_speed_kmh: 0, max_speed_kmh: 0,
    weekdays: [], time_from: '', time_to: '',
    actions: {},
    cooldown_sec: 0, active: true, created_at: '',
  })

  // openHits открывает историю сработок правила.
  const openHits = async (rule: SecurityRule) => {
    setHitsRule(rule)
    setHits([])
    setRejects([])
    setHitsLoading(true)
    try {
      // Пропуски — память движка: их недоступность (старый сервер) не
      // должна мешать показу сработок.
      const [res, rej] = await Promise.all([
        securityRulesAPI.hits(rule.id, 50),
        securityRulesAPI.rejects(rule.id, 20).catch(() => ({ data: { rejects: [] as SecurityRuleReject[] } })),
      ])
      setHits(res.data.hits ?? [])
      setRejects(rej.data.rejects ?? [])
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.loadFailed'))
    } finally {
      setHitsLoading(false)
    }
  }

  const edit = (rule: SecurityRule) => {
    setDraft({ ...rule })
    setHaQuery('')
    setHeadersText(Object.entries(rule.actions.http?.headers || {})
      .map(([k, v]) => `${k}: ${v}`)
      .join('\n'))
  }

  const save = async () => {
    if (!draft) return
    if (!draft.name.trim()) {
      error(t('scenariosPage.nameRequired'))
      return
    }
    setBusy(true)
    try {
      await securityRulesAPI.save(draft.id || 'new', {
        name: draft.name.trim(),
        mode_codes: draft.mode_codes,
        zone_ids: draft.zone_ids,
        source: draft.source,
        object_classes: draft.object_classes,
        match_types: draft.match_types,
        plate_patterns: draft.plate_patterns,
        speech_patterns: draft.speech_patterns || [],
        require_face_sec: draft.require_face_sec || 0,
        plate_cooldown_sec: draft.plate_cooldown_sec,
        any_mode: draft.any_mode,
        camera_ids: draft.camera_ids,
        colors: draft.colors,
        directions: draft.directions,
        user_ids: draft.user_ids,
        face_ids: draft.face_ids,
        min_similarity: draft.min_similarity || 0,
        min_confidence: draft.min_confidence || 0,
        min_speed_kmh: draft.min_speed_kmh || 0,
        max_speed_kmh: draft.max_speed_kmh || 0,
        weekdays: draft.weekdays,
        time_from: draft.time_from,
        time_to: draft.time_to,
        actions: draft.actions,
        cooldown_sec: draft.cooldown_sec,
        active: draft.active,
      })
      setDraft(null)
      await load()
      success(t('scenariosPage.saved'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.saveFailed'))
    } finally {
      setBusy(false)
    }
  }

  const remove = async (rule: SecurityRule) => {
    if (!window.confirm(t('scenariosPage.deleteConfirm', { name: rule.name }))) return
    try {
      await securityRulesAPI.remove(rule.id)
      await load()
      success(t('scenariosPage.deleted'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('scenariosPage.saveFailed'))
    }
  }

  const toggle = <T,>(list: T[], v: T): T[] =>
    list.includes(v) ? list.filter((x) => x !== v) : [...list, v]

  // Список для выпадающего списка: при поиске — только подходящие по имени
  // или entity_id. Выбранная сущность остаётся в списке, даже если не
  // подходит под фильтр: иначе select показал бы «ничего не выбрано», а в
  // сценарии осталось бы старое значение.
  const selectedHA = draft?.actions.home_assistant?.entity_id || ''
  const haOptions = (() => {
    const q = haQuery.trim().toLowerCase()
    const list = q
      ? haEntities.filter((e) =>
          e.name.toLowerCase().includes(q) || e.entity_id.toLowerCase().includes(q))
      : haEntities
    if (selectedHA && !list.some((e) => e.entity_id === selectedHA)) {
      const cur = haEntities.find((e) => e.entity_id === selectedHA)
      if (cur) return [cur, ...list]
    }
    return list
  })()

  const cameraName = (id: string) => cameras.find((c) => c.id === id)?.name || id.slice(0, 8)
  const userName = (id: string) => users.find((u) => u.id === id)?.username || id.slice(0, 8)
  const faceName = (id: string) => faces.find((f) => f.id === id)?.name || id.slice(0, 8)

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
        <h2 style={{ display: 'flex', alignItems: 'center', gap: 8, margin: 0 }}>
          <Zap size={22} />
          {t('scenariosPage.title')}
        </h2>
        {canManage && (
          <button className="btn btn-primary btn-sm" onClick={() => { setDraft(empty()); setHeadersText(''); setHaQuery('') }}>
            <Plus size={14} />
            {t('scenariosPage.add')}
          </button>
        )}
      </div>
      <div style={{ fontSize: 13, color: 'var(--text-secondary)', marginBottom: 16 }}>
        {t('scenariosPage.hint')}
      </div>

      {/* Связь с Home Assistant: адрес и долгосрочный токен. Задаётся
          один раз, чтобы в сценарии выбрать реле ворот из списка, а не
          вписывать URL и токен в каждое правило. */}
      {canSettings && (
        <div className="card" style={{ padding: 12, marginBottom: 16 }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, fontWeight: 600, fontSize: 14, marginBottom: 6 }}>
            <Home size={16} />
            {t('scenariosPage.haTitle')}
          </div>
          <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 8 }}>
            {t('scenariosPage.haHint')}
          </div>
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
            <input className="input" style={{ flex: 1, minWidth: 240 }}
              placeholder="http://192.168.1.30:8123"
              value={haUrl}
              onChange={(e) => setHaUrl(e.target.value)} />
            <input className="input" style={{ flex: 1, minWidth: 200 }} type="password"
              placeholder={haHasToken ? t('scenariosPage.haTokenSet') : t('scenariosPage.haTokenPlaceholder')}
              value={haToken}
              onChange={(e) => setHaToken(e.target.value)} />
            <button className="btn btn-outline btn-sm" disabled={haBusy} onClick={() => void testHA()}>
              {t('scenariosPage.haTest')}
            </button>
            <button className="btn btn-primary btn-sm" disabled={haBusy} onClick={() => void saveHA()}>
              {t('scenariosPage.haSave')}
            </button>
          </div>
          <div style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
            {t('scenariosPage.haTokenHint')}
          </div>
        </div>
      )}

      {items.length === 0 ? (
        <div className="card" style={{ padding: 20, fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('scenariosPage.empty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {items.map((rule) => (
            <div key={rule.id} className="card"
              style={{ padding: 12, opacity: rule.active ? 1 : 0.55 }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', gap: 10, flexWrap: 'wrap' }}>
                <div style={{ minWidth: 0 }}>
                  <strong style={{ fontSize: 15 }}>{rule.name}</strong>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 6 }}>
                    <span style={{ color: 'var(--text-primary)' }}>{t('scenariosPage.when')}:</span>{' '}
                    {describeWhen(rule, t, cameraName, userName, faceName)}
                  </div>
                  <div style={{ display: 'flex', gap: 10, flexWrap: 'wrap', marginTop: 6, fontSize: 12 }}>
                    {rule.actions.open_door && <span>🔓 {t('scenariosPage.actDoor')}</span>}
                    {rule.actions.home_assistant && <span>🏠 {rule.actions.home_assistant.entity_id}</span>}
                    {rule.actions.http && <span>🌐 {rule.actions.http.url}</span>}
                    {rule.actions.notify && (
                      <span>
                        🔔 {t('scenariosPage.actNotify')}
                        {/* Каналы и вложение: без них не видно, что сценарий
                            шлёт видео только в Telegram, а не во все каналы. */}
                        {rule.actions.notify.channels && rule.actions.notify.channels.length > 0
                          ? ` → ${rule.actions.notify.channels.map((c) => t(`scenariosPage.notifyChannel_${c}`, { defaultValue: c })).join(', ')}`
                          : ''}
                        {rule.actions.notify.attachment
                          ? ` · ${t(`scenariosPage.notifyAttach_${rule.actions.notify.attachment}`, { defaultValue: rule.actions.notify.attachment })}`
                          : ''}
                      </span>
                    )}
                    {rule.actions.speak && (
                      <span>
                        🔊 {rule.actions.speak.text}
                        {/* Куда звучит фраза: без этого не видно, что сценарий
                            говорит не на динамике камеры события. */}
                        {rule.actions.speak.camera_ids && rule.actions.speak.camera_ids.length > 0
                          ? ` → ${rule.actions.speak.camera_ids.map(cameraName).join(', ')}`
                          : ''}
                      </span>
                    )}
                    {rule.actions.record && <span>🎬 {t('scenariosPage.actRecord')}</span>}
                  </div>
                  {/* Последнее срабатывание — как в «Наблюдении»: по числам
                      видно, живой ли сценарий и когда он работал в последний
                      раз. Без этой строки «не срабатывает» одинаково
                      выглядит и когда нет подходящих событий, и когда в
                      условии ошибка. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                    {t('scenariosPage.meta', {
                      count: rule.triggered_count ?? 0,
                      when: rule.last_triggered_at
                        ? formatWhen(rule.last_triggered_at)
                        : t('scenariosPage.never'),
                    })}
                    {rule.last_trigger_detail ? ` · ${rule.last_trigger_detail}` : ''}
                  </div>
                </div>
                {canManage && (
                  <div style={{ display: 'flex', gap: 6, alignItems: 'flex-start' }}>
                    {/* История сработок — рядом с «Редактировать»: нужна
                        ровно тогда, когда сценарий только что сработал и
                        надо понять, по какому кадру. */}
                    <button className="btn btn-outline btn-sm" onClick={() => void openHits(rule)}
                      title={t('scenariosPage.historyHint')}>
                      <History size={13} />
                      {t('scenariosPage.history')}
                    </button>
                    <button className="btn btn-outline btn-sm" onClick={() => edit(rule)}>
                      <Save size={13} />
                      {t('scenariosPage.edit')}
                    </button>
                    <button className="btn btn-outline btn-sm" style={{ color: 'var(--danger)' }}
                      onClick={() => void remove(rule)}>
                      <Trash2 size={13} />
                    </button>
                  </div>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {draft && (
        <div className="card" style={{ padding: 16, marginTop: 16, display: 'flex', flexDirection: 'column', gap: 14 }}>
          <input className="input" placeholder={t('scenariosPage.namePlaceholder')}
            value={draft.name}
            onChange={(e) => setDraft({ ...draft, name: e.target.value })} />

          {/* --- Когда срабатывает ------------------------------------ */}
          <div>
            <h4 style={{ fontSize: 14, margin: '0 0 8px' }}>{t('scenariosPage.when')}</h4>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
              <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center', fontSize: 13 }}>
                <span style={{ color: 'var(--text-secondary)' }}>{t('scenariosPage.source')}</span>
                <select className="input" style={{ maxWidth: 220 }} value={draft.source}
                  onChange={(e) => {
                    const source = e.target.value
                    setDraft({
                      ...draft,
                      source,
                      // Сценарий по речи не смотрит на классы, номера и
                      // справочники: оставленные от другого источника
                      // условия сделали бы его невыполнимым молча.
                      ...(source === 'speech'
                        ? {
                            object_classes: [], match_types: [], plate_patterns: [],
                            colors: [], directions: [], face_ids: [],
                            min_similarity: 0, min_confidence: 0,
                            min_speed_kmh: 0, max_speed_kmh: 0,
                          }
                        : {}),
                    })
                  }}>
                  <option value="detection">{t('securityPage.ruleSource_detection')}</option>
                  <option value="acs">{t('securityPage.ruleSource_acs')}</option>
                  <option value="external">{t('securityPage.ruleSource_external')}</option>
                  <option value="speech">{t('securityPage.ruleSource_speech')}</option>
                </select>
              </div>

              {draft.source === 'detection' && (
                <>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.classes')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {['plate', 'face', 'car', 'truck', 'person', 'dog'].map((c) => (
                      <button key={c} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${draft.object_classes.includes(c) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({ ...draft, object_classes: toggle(draft.object_classes, c) })}>
                        {c === 'plate' ? t('eventsPage.classPlate')
                          : c === 'face' ? t('eventsPage.classFace')
                          : c}
                      </button>
                    ))}
                  </div>

                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.plates')}
                  </div>
                  <input className="input" style={{ fontSize: 13 }}
                    placeholder={t('securityPage.rulePlatesPlaceholder')}
                    value={draft.plate_patterns.join(', ')}
                    onChange={(e) => setDraft({
                      ...draft,
                      plate_patterns: e.target.value.split(',').map((s) => s.trim()).filter(Boolean),
                    })} />
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('securityPage.rulePlatesHint')}
                  </div>

                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.colors')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {COLORS.map((c) => (
                      <button key={c} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${draft.colors.includes(c) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({ ...draft, colors: toggle(draft.colors, c) })}>
                        {t(`scenariosPage.color_${c}`, { defaultValue: c })}
                      </button>
                    ))}
                  </div>

                  {/* Справочник номеров: срабатывать на «свой» номер из базы
                      распознавания или, наоборот, на чужой. Это ответ на
                      «приехал любой наш автомобиль», без перечисления
                      номеров шаблонами. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.matchTypes')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {MATCH_TYPES.map((m) => (
                      <button key={m} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${draft.match_types.includes(m) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({ ...draft, match_types: toggle(draft.match_types, m) })}>
                        {t(`scenariosPage.matchType_${m}`)}
                      </button>
                    ))}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.matchTypesHint')}
                  </div>

                  {/* Пользователь автомобиля: связь ведётся в справочнике
                      номеров («Распознавание»). Показываем, только если
                      список пользователей доступен — иначе выбрать не из
                      чего. */}
                  {users.length > 0 && (
                    <>
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.users')}
                      </div>
                      <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                        {users.map((u) => (
                          <button key={u.id} style={{ fontSize: 12 }}
                            className={`btn btn-sm ${draft.user_ids.includes(u.id) ? 'btn-primary' : 'btn-outline'}`}
                            onClick={() => setDraft({ ...draft, user_ids: toggle(draft.user_ids, u.id) })}>
                            {u.username}
                          </button>
                        ))}
                      </div>
                      <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.usersHint')}
                      </div>
                    </>
                  )}

                  {/* Конкретное лицо из справочника «Распознавание»: «пришёл
                      Иван — открыть дверь». Сравниваются идентификаторы,
                      поэтому переименование лица или объединение дубля
                      сценарий не ломает. */}
                  {faces.length > 0 && (
                    <>
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.faces')}
                      </div>
                      <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                        {faces.map((f) => (
                          <button key={f.id} style={{ fontSize: 12 }}
                            className={`btn btn-sm ${draft.face_ids.includes(f.id) ? 'btn-primary' : 'btn-outline'}`}
                            onClick={() => {
                              const face_ids = toggle(draft.face_ids, f.id)
                              // Класс «Лицо» добавляем сами: без него событие
                              // распознавания лица не совпадёт с условием, и
                              // сценарий молча не сработает.
                              const object_classes = face_ids.length > 0 && !draft.object_classes.includes('face')
                                ? [...draft.object_classes, 'face']
                                : draft.object_classes
                              setDraft({ ...draft, face_ids, object_classes })
                            }}>
                            {f.name}
                          </button>
                        ))}
                      </div>
                      <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.facesHint')}
                      </div>
                    </>
                  )}

                  {/* Уверенность: насколько сильно нужно верить детектору и
                      совпадению со справочником. 30.12.2026 сценарий «himik
                      лицо» открыл калитку по чужому человеку: лицо 14×24
                      пикселя, оценка детектора 0.58, похожесть 0.40 — и этого
                      хватило. Порог здесь свой у сценария: общий порог
                      распознавания один на всё и для двери слишком мягкий. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.trust')}
                  </div>
                  <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', alignItems: 'flex-end' }}>
                    <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
                      <span style={{ color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.minSimilarity')}
                      </span>
                      <input className="input" type="number" style={{ width: 120, fontSize: 13 }}
                        min={0} max={1} step={0.05}
                        value={draft.min_similarity || ''}
                        placeholder="0"
                        onChange={(e) => setDraft({
                          ...draft,
                          min_similarity: Math.min(1, Math.max(0, Number(e.target.value) || 0)),
                        })} />
                    </label>
                    <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
                      <span style={{ color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.minConfidence')}
                      </span>
                      <input className="input" type="number" style={{ width: 120, fontSize: 13 }}
                        min={0} max={1} step={0.05}
                        value={draft.min_confidence || ''}
                        placeholder="0"
                        onChange={(e) => setDraft({
                          ...draft,
                          min_confidence: Math.min(1, Math.max(0, Number(e.target.value) || 0)),
                        })} />
                    </label>
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.trustHint')}
                  </div>

                  {/* Скорость машины: «быстрее 60 км/ч» — превышение, «медленнее
                      10» — подозрительное топтание у ворот. Скорость меряется
                      по двум рубежам в настройках детекции камеры; событие
                      без замера условие не выполняет. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speedRange')}
                  </div>
                  <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', alignItems: 'flex-end' }}>
                    <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
                      <span style={{ color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.minSpeed')}
                      </span>
                      <input className="input" type="number" style={{ width: 140, fontSize: 13 }}
                        min={0} max={400} step={5}
                        value={draft.min_speed_kmh || ''}
                        placeholder="0"
                        onChange={(e) => setDraft({
                          ...draft,
                          min_speed_kmh: Math.min(400, Math.max(0, Number(e.target.value) || 0)),
                        })} />
                    </label>
                    <label style={{ display: 'grid', gap: 4, fontSize: 12 }}>
                      <span style={{ color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.maxSpeed')}
                      </span>
                      <input className="input" type="number" style={{ width: 140, fontSize: 13 }}
                        min={0} max={400} step={5}
                        value={draft.max_speed_kmh || ''}
                        placeholder="0"
                        onChange={(e) => setDraft({
                          ...draft,
                          max_speed_kmh: Math.min(400, Math.max(0, Number(e.target.value) || 0)),
                        })} />
                    </label>
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speedHint')}
                  </div>

                  {/* Направление пересечения линии камеры: «заехал» и
                      «выехал» на одной камере различаются только им. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.directions')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {DIRECTIONS.map((d) => (
                      <button key={d} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${draft.directions.includes(d) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({ ...draft, directions: toggle(draft.directions, d) })}>
                        {t(`scenariosPage.direction_${d}`)}
                      </button>
                    ))}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.directionsHint')}
                  </div>
                </>
              )}

              {/* Речь: стоп-слова и фразы. Сравнение по словам, поэтому
                  «караул» совпадёт с «Караул!», а «открой калитку» — с
                  «открой калитку, пожалуйста», но не с «открывай». */}
              {draft.source === 'speech' && (
                <>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speechPatterns')}
                  </div>
                  <textarea className="input" rows={2} style={{ fontSize: 13 }}
                    placeholder={t('scenariosPage.speechPatternsPlaceholder')}
                    value={draft.speech_patterns.join('\n')}
                    onChange={(e) => setDraft({
                      ...draft,
                      speech_patterns: e.target.value
                        .split(/[\n,]/).map((s) => s.trim()).filter(Boolean),
                    })} />
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speechPatternsHint')}
                  </div>

                  {/* Чей голос: «свой» (есть в справочнике голосов) или
                      наоборот — чужой. Сравнение со справочником делает
                      сервер по вектору говорящего. */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speechMatchTypes')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {['known', 'unknown'].map((m) => (
                      <button key={m} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${draft.match_types.includes(m) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({ ...draft, match_types: toggle(draft.match_types, m) })}>
                        {t(`scenariosPage.matchType_${m}`)}
                      </button>
                    ))}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speechMatchTypesHint')}
                  </div>

                  {/* Владелец голоса: связь ведётся при записи эталона
                      («Запомнить голос» в журнале звуков). */}
                  {users.length > 0 && (
                    <>
                      <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.users')}
                      </div>
                      <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                        {users.map((u) => (
                          <button key={u.id} style={{ fontSize: 12 }}
                            className={`btn btn-sm ${draft.user_ids.includes(u.id) ? 'btn-primary' : 'btn-outline'}`}
                            onClick={() => setDraft({ ...draft, user_ids: toggle(draft.user_ids, u.id) })}>
                            {u.username}
                          </button>
                        ))}
                      </div>
                      <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                        {t('scenariosPage.usersVoiceHint')}
                      </div>
                    </>
                  )}

                  {/* Короткое слово голосом не опознать: вектор говорящего
                      считается только по фразе длиннее секунды. Без этой
                      подсказки сценарий «слово + пользователь» выглядит
                      исправным, но не срабатывает никогда. */}
                  {(draft.user_ids.length > 0 || draft.match_types.length > 0) && (
                    <div style={{ fontSize: 11, color: 'var(--warning, #f59e0b)' }}>
                      {t('scenariosPage.speechVoiceLengthHint')}
                    </div>
                  )}

                  {/* Подтверждение лицом: голос можно записать, поэтому для
                      открытия двери сценарий может требовать, чтобы владелец
                      был виден в кадре той же камеры. */}
                  <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                    <input type="checkbox" checked={draft.require_face_sec > 0}
                      onChange={(e) => setDraft({
                        ...draft,
                        require_face_sec: e.target.checked ? 10 : 0,
                      })} />
                    {t('scenariosPage.faceConfirm')}
                    {draft.require_face_sec > 0 && (
                      <input className="input" type="number" min={1} max={60} style={{ width: 80 }}
                        value={draft.require_face_sec}
                        onChange={(e) => setDraft({
                          ...draft,
                          require_face_sec: Math.min(60, Math.max(1, Number(e.target.value) || 1)),
                        })} />
                    )}
                    {draft.require_face_sec > 0 && (
                      <span style={{ color: 'var(--text-secondary)', fontSize: 12 }}>
                        {t('scenariosPage.faceConfirmSec')}
                      </span>
                    )}
                  </label>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.faceConfirmHint')}
                  </div>
                </>
              )}

              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {t('scenariosPage.cameras')}
              </div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                {cameras.map((c) => (
                  <button key={c.id} style={{ fontSize: 12 }}
                    className={`btn btn-sm ${draft.camera_ids.includes(c.id) ? 'btn-primary' : 'btn-outline'}`}
                    onClick={() => setDraft({ ...draft, camera_ids: toggle(draft.camera_ids, c.id) })}>
                    {c.name}
                  </button>
                ))}
              </div>

              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {t('scenariosPage.days')}
              </div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                {DAYS.map((d) => (
                  <button key={d.key} style={{ fontSize: 12 }}
                    className={`btn btn-sm ${draft.weekdays.includes(d.n) ? 'btn-primary' : 'btn-outline'}`}
                    onClick={() => setDraft({ ...draft, weekdays: toggle(draft.weekdays, d.n) })}>
                    {t(`scenariosPage.day_${d.key}`)}
                  </button>
                ))}
              </div>

              <div style={{ display: 'flex', gap: 10, alignItems: 'center', flexWrap: 'wrap', fontSize: 13 }}>
                <span style={{ color: 'var(--text-secondary)' }}>{t('scenariosPage.timeWindow')}</span>
                <input className="input" type="time" style={{ width: 110 }}
                  value={draft.time_from}
                  onChange={(e) => setDraft({ ...draft, time_from: e.target.value })} />
                <span>—</span>
                <input className="input" type="time" style={{ width: 110 }}
                  value={draft.time_to}
                  onChange={(e) => setDraft({ ...draft, time_to: e.target.value })} />
                {(draft.time_from || draft.time_to) && (
                  <button className="btn btn-outline btn-sm" style={{ fontSize: 12 }}
                    onClick={() => setDraft({ ...draft, time_from: '', time_to: '' })}>
                    {t('scenariosPage.timeAny')}
                  </button>
                )}
              </div>
              <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                {t('scenariosPage.timeHint')}
              </div>

              <div style={{ display: 'flex', gap: 10, alignItems: 'center', flexWrap: 'wrap', fontSize: 13 }}>
                <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
                  {t('securityPage.rulePlateCooldown')}
                  <input className="input" type="number" min={0} max={3600} style={{ width: 90 }}
                    value={draft.plate_cooldown_sec}
                    onChange={(e) => setDraft({ ...draft, plate_cooldown_sec: Number(e.target.value) })} />
                </label>
              </div>

              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={draft.any_mode}
                  onChange={(e) => setDraft({ ...draft, any_mode: e.target.checked })} />
                {t('securityPage.ruleAnyMode')}
              </label>
            </div>
          </div>

          {/* --- Что сделать ------------------------------------------ */}
          <div>
            <h4 style={{ fontSize: 14, margin: '0 0 8px' }}>{t('scenariosPage.then')}</h4>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
              {/* Открыть дверь СКУД */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.open_door}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: {
                      ...draft.actions,
                      open_door: e.target.checked
                        ? { controller_id: controllers[0]?.id || '', door_id: '1' }
                        : undefined,
                    },
                  })} />
                <Lock size={14} />
                {t('scenariosPage.actDoor')}
              </label>
              {draft.actions.open_door && (
                <div style={{ display: 'flex', gap: 8, paddingLeft: 24, flexWrap: 'wrap' }}>
                  <select className="input" style={{ maxWidth: 240 }}
                    value={draft.actions.open_door.controller_id}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: {
                        ...draft.actions,
                        open_door: { ...draft.actions.open_door!, controller_id: e.target.value, door_id: '' },
                      },
                    })}>
                    <option value="">{t('securityPage.ruleDoorController')}</option>
                    {controllers.map((c) => <option key={c.id} value={c.id}>{c.name}</option>)}
                  </select>
                  {doors.length > 0 ? (
                    <select className="input" style={{ maxWidth: 240 }}
                      value={draft.actions.open_door.door_id}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: {
                          ...draft.actions,
                          open_door: { ...draft.actions.open_door!, door_id: e.target.value },
                        },
                      })}>
                      <option value="">{t('securityPage.ruleDoor')}</option>
                      {doors.map((d) => (
                        <option key={d.id} value={d.id}>{d.name || d.id}</option>
                      ))}
                    </select>
                  ) : (
                    <input className="input" style={{ maxWidth: 120 }}
                      placeholder={t('securityPage.ruleDoorID')}
                      value={draft.actions.open_door.door_id}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: {
                          ...draft.actions,
                          open_door: { ...draft.actions.open_door!, door_id: e.target.value },
                        },
                      })} />
                  )}
                </div>
              )}

              {/* HTTP-запрос в Home Assistant или другую систему */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.http}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: {
                      ...draft.actions,
                      http: e.target.checked ? { url: '', method: 'POST', body: '' } : undefined,
                    },
                  })} />
                <Globe size={14} />
                {t('securityPage.ruleActHTTP')}
              </label>
              {draft.actions.http && (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 6, paddingLeft: 24 }}>
                  <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                    <select className="input" style={{ maxWidth: 110 }}
                      value={draft.actions.http.method || 'POST'}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: { ...draft.actions, http: { ...draft.actions.http!, method: e.target.value } },
                      })}>
                      {['POST', 'GET', 'PUT', 'PATCH'].map((m) => (
                        <option key={m} value={m}>{m}</option>
                      ))}
                    </select>
                    <input className="input" style={{ flex: 1, minWidth: 260 }}
                      placeholder={t('securityPage.ruleHTTPUrl')}
                      value={draft.actions.http.url}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: { ...draft.actions, http: { ...draft.actions.http!, url: e.target.value } },
                      })} />
                  </div>
                  <textarea className="input" rows={2} style={{ fontFamily: 'monospace', fontSize: 12 }}
                    placeholder={t('securityPage.ruleHTTPBody')}
                    value={draft.actions.http.body || ''}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: { ...draft.actions, http: { ...draft.actions.http!, body: e.target.value } },
                    })} />
                  <textarea className="input" rows={2} style={{ fontFamily: 'monospace', fontSize: 12 }}
                    placeholder={t('securityPage.ruleHTTPHeaders')}
                    value={headersText}
                    onChange={(e) => {
                      setHeadersText(e.target.value)
                      const headers: Record<string, string> = {}
                      for (const line of e.target.value.split('\n')) {
                        const i = line.indexOf(':')
                        if (i <= 0) continue
                        headers[line.slice(0, i).trim()] = line.slice(i + 1).trim()
                      }
                      setDraft({
                        ...draft,
                        actions: { ...draft.actions, http: { ...draft.actions.http!, headers } },
                      })
                    }} />
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('securityPage.ruleHTTPHint')}
                  </div>
                </div>
              )}

              {/* Home Assistant: реле ворот, кнопка, сценарий. Список
                  берётся из самого HA, поэтому имена и состояния — как в нём. */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.home_assistant}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: {
                      ...draft.actions,
                      home_assistant: e.target.checked
                        ? { entity_id: haEntities[0]?.entity_id || '', action: 'turn_on' }
                        : undefined,
                    },
                  })} />
                <Home size={14} />
                {t('scenariosPage.actHA')}
              </label>
              {draft.actions.home_assistant && (
                <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', paddingLeft: 24 }}>
                  {/* Поиск над списком: ищет и по имени («Vorota»), и по
                      entity_id («kc868») — без него в списке из сотен
                      сущностей нужное реле не найти. */}
                  <input className="input" style={{ flexBasis: '100%', fontSize: 13 }}
                    placeholder={t('scenariosPage.haSearch')}
                    value={haQuery}
                    onChange={(e) => setHaQuery(e.target.value)} />
                  <select className="input" style={{ flex: 1, minWidth: 260 }}
                    value={draft.actions.home_assistant.entity_id}
                    onChange={(e) => {
                      const ent = haEntities.find((x) => x.entity_id === e.target.value)
                      // Действие зависит от домена: для ворот — «открыть»,
                      // для кнопки — «нажать», для реле — «включить».
                      const acts = haActions(ent?.domain || '')
                      setDraft({
                        ...draft,
                        actions: {
                          ...draft.actions,
                          home_assistant: {
                            entity_id: e.target.value,
                            action: acts.some((a) => a.value === draft.actions.home_assistant?.action)
                              ? draft.actions.home_assistant?.action
                              : acts[0]?.value,
                          },
                        },
                      })
                    }}>
                    <option value="">{t('scenariosPage.haEntity')}</option>
                    {haOptions.map((e) => (
                      <option key={e.entity_id} value={e.entity_id}>
                        {e.name} — {e.entity_id}
                      </option>
                    ))}
                  </select>
                  <select className="input" style={{ maxWidth: 180 }}
                    value={draft.actions.home_assistant.action || 'turn_on'}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: {
                        ...draft.actions,
                        home_assistant: { ...draft.actions.home_assistant!, action: e.target.value },
                      },
                    })}>
                    {haActions(haEntities.find((x) => x.entity_id === draft.actions.home_assistant?.entity_id)?.domain || '')
                      .map((a) => (
                        <option key={a.value} value={a.value}>{t(`scenariosPage.${a.key}`)}</option>
                      ))}
                  </select>
                </div>
              )}

              {/* Уведомление */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.notify}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: { ...draft.actions, notify: e.target.checked ? {} : undefined },
                  })} />
                <Bell size={14} />
                {t('securityPage.ruleActNotify')}
              </label>
              {draft.actions.notify && (
                <div style={{ marginLeft: 24, display: 'flex', flexDirection: 'column', gap: 6 }}>
                  <input className="input" style={{ fontSize: 13 }}
                    placeholder={t('scenariosPage.notifyPlaceholder')}
                    value={draft.actions.notify.detail || ''}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: {
                        ...draft.actions,
                        notify: { ...draft.actions.notify!, detail: e.target.value },
                      },
                    })} />
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.notifyTextHint')}
                  </div>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.notifyChannels')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {['telegram', 'max', 'push'].map((ch) => (
                      <button key={ch} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${(draft.actions.notify!.channels || []).includes(ch) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({
                          ...draft,
                          actions: {
                            ...draft.actions,
                            notify: {
                              ...draft.actions.notify!,
                              channels: toggle(draft.actions.notify!.channels || [], ch),
                            },
                          },
                        })}>
                        {t(`scenariosPage.notifyChannel_${ch}`)}
                      </button>
                    ))}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.notifyChannelsHint')}
                  </div>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.notifyAttach')}
                  </div>
                  <select className="input" style={{ maxWidth: 280, fontSize: 13 }}
                    value={draft.actions.notify!.attachment || ''}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: {
                        ...draft.actions,
                        notify: { ...draft.actions.notify!, attachment: e.target.value },
                      },
                    })}>
                    <option value="">{t('scenariosPage.notifyAttach_default')}</option>
                    <option value="text">{t('scenariosPage.notifyAttach_text')}</option>
                    {/* Снимка у события речи нет — для сценария по речи
                        предлагаем звук фразы вместо него. */}
                    {draft.source !== 'speech' && (
                      <option value="snapshot">{t('scenariosPage.notifyAttach_snapshot')}</option>
                    )}
                    <option value="clip">{t('scenariosPage.notifyAttach_clip')}</option>
                    {draft.source === 'speech' && (
                      <option value="audio">{t('scenariosPage.notifyAttach_audio')}</option>
                    )}
                  </select>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.notifyAttachHint')}
                  </div>
                </div>
              )}

              {/* Озвучка на динамике камеры */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.speak}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: { ...draft.actions, speak: e.target.checked ? { text: '' } : undefined },
                  })} />
                <Volume2 size={14} />
                {t('securityPage.ruleActSpeak')}
              </label>
              {draft.actions.speak && (
                <div style={{ marginLeft: 24, display: 'flex', flexDirection: 'column', gap: 6 }}>
                  <input className="input" style={{ fontSize: 13 }}
                    placeholder={t('scenariosPage.speakPlaceholder')}
                    value={draft.actions.speak.text}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: { ...draft.actions, speak: { ...draft.actions.speak!, text: e.target.value } },
                    })} />
                  {/* Камеры, на которых звучит фраза. Пусто — динамик камеры
                      события; список нужен там, где событие приходит с одной
                      камеры, а динамик стоит на другой (ворота, въезд). */}
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speakCameras')}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {cameras.map((c) => (
                      <button key={c.id} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${(draft.actions.speak!.camera_ids || []).includes(c.id) ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({
                          ...draft,
                          actions: {
                            ...draft.actions,
                            speak: {
                              ...draft.actions.speak!,
                              camera_ids: toggle(draft.actions.speak!.camera_ids || [], c.id),
                            },
                          },
                        })}>
                        {c.name}
                      </button>
                    ))}
                  </div>
                  <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.speakCamerasHint')}
                  </div>
                </div>
              )}

              {/* Запись клипа */}
              <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
                <input type="checkbox" checked={!!draft.actions.record}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: {
                      ...draft.actions,
                      record: e.target.checked ? { pre_sec: 10, post_sec: 30 } : undefined,
                    },
                  })} />
                <Film size={14} />
                {t('securityPage.ruleActRecord')}
              </label>
            </div>
          </div>

          <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
            <input type="checkbox" checked={draft.active}
              onChange={(e) => setDraft({ ...draft, active: e.target.checked })} />
            {t('scenariosPage.active')}
          </label>

          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void save()}>
              {busy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
              {t('scenariosPage.save')}
            </button>
            <button className="btn btn-outline btn-sm" onClick={() => setDraft(null)}>
              {t('scenariosPage.cancel')}
            </button>
          </div>
        </div>
      )}

      {/* История сработок правила: кадр, когда, насколько уверенно
          сработало и что сценарий сделал. Снимок берётся по ссылке из
          журнала событий — у события СКУД его нет. */}
      {hitsRule && (
        <div
          onClick={() => setHitsRule(null)}
          style={{
            position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.6)',
            display: 'flex', alignItems: 'center', justifyContent: 'center',
            zIndex: 1000, padding: 20,
          }}
        >
          <div
            onClick={(e) => e.stopPropagation()}
            className="card"
            style={{
              maxWidth: 900, width: '100%', display: 'grid', gap: 12,
              maxHeight: '88vh', overflowY: 'auto',
            }}
          >
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
              <h3 style={{ margin: 0, fontSize: 15 }}>
                {t('scenariosPage.historyTitle', { name: hitsRule.name })}
              </h3>
              <button className="btn btn-outline btn-sm" onClick={() => setHitsRule(null)}>
                <X size={14} />
              </button>
            </div>

            {hitsLoading && (
              <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                <Loader2 size={14} className="spin" /> {t('scenariosPage.historyLoading')}
              </div>
            )}
            {!hitsLoading && hits.length === 0 && (
              <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                {t('scenariosPage.historyEmpty')}
              </div>
            )}
            {!hitsLoading && hits.map((hit) => (
              <div key={hit.id} style={{
                display: 'flex', gap: 10, padding: 10,
                border: '1px solid var(--border)', borderRadius: 8,
              }}>
                {hit.snapshot_url && hit.event_id ? (
                  <img
                    src={archiveAPI.snapshotUrl(hit.event_id)}
                    alt=""
                    style={{ width: 128, height: 72, objectFit: 'cover', borderRadius: 6, background: '#000' }}
                  />
                ) : (
                  <div style={{
                    width: 128, height: 72, borderRadius: 6, background: 'var(--input-bg, #12141a)',
                    display: 'flex', alignItems: 'center', justifyContent: 'center',
                    fontSize: 11, color: 'var(--text-secondary)', textAlign: 'center',
                  }}>
                    {t('scenariosPage.historyNoSnapshot')}
                  </div>
                )}
                <div style={{ display: 'grid', gap: 3, fontSize: 12, minWidth: 0 }}>
                  <div>
                    <strong>{formatWhen(hit.at)}</strong>
                    {/* «Подробность» уже начинается с камеры («домофон · himik»),
                        поэтому вторым её не печатаем: «домофон · домофон · himik». */}
                    {hit.detail
                      ? ` · ${hit.detail}`
                      : hit.camera_name ? ` · ${hit.camera_name}` : ''}
                  </div>
                  <div style={{ color: 'var(--text-secondary)' }}>
                    {hit.object_class ? `${hit.object_class}` : ''}
                    {hit.matched_name ? ` · ${hit.matched_name}` : ''}
                    {hit.plate_text ? ` · ${hit.plate_text}` : ''}
                    {hit.similarity > 0
                      ? ` · ${t('scenariosPage.hitSimilarity', { value: Math.round(hit.similarity * 100) })}`
                      : ''}
                    {hit.confidence > 0
                      ? ` · ${t('scenariosPage.hitConfidence', { value: Math.round(hit.confidence * 100) })}`
                      : ''}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {Object.entries(hit.actions).map(([key, value]) => (
                      <span key={key} style={{
                        fontSize: 11, padding: '1px 6px', borderRadius: 999,
                        border: '1px solid var(--border)', color: 'var(--text-secondary)',
                      }}>
                        {t(`scenariosPage.hitAction_${key}`, { defaultValue: key })}
                        {value ? `: ${value}` : ''}
                      </span>
                    ))}
                  </div>
                </div>
              </div>
            ))}

            {/* Пропуски: события подходили сценарию, но не прошли порог
                уверенности/похожести либо попали в паузу. Рядом с историей —
                потому что читают их вместе: «сработало вот так, а вот это
                не сработало и вот почему». */}
            {!hitsLoading && (
              <div style={{ display: 'grid', gap: 8, marginTop: 4 }}>
                <div style={{ fontSize: 13, fontWeight: 600 }}>
                  {t('scenariosPage.rejectsTitle')}
                </div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                  {t('scenariosPage.rejectsHint')}
                </div>
                {rejects.length === 0 && (
                  <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                    {t('scenariosPage.rejectsEmpty')}
                  </div>
                )}
                {rejects.map((rej, idx) => (
                  <div key={`${rej.at}-${idx}`} style={{
                    display: 'grid', gap: 3, padding: 10, fontSize: 12,
                    border: '1px dashed var(--border)', borderRadius: 8,
                  }}>
                    <div>
                      <strong>{formatWhen(rej.at)}</strong>
                      {rej.camera_name ? ` · ${rej.camera_name}` : ''}
                      {rej.matched_name ? ` · ${rej.matched_name}` : ''}
                      {rej.plate_text ? ` · ${rej.plate_text}` : ''}
                      {rej.object_class ? ` · ${rej.object_class}` : ''}
                    </div>
                    <div style={{ color: 'var(--text-secondary)' }}>
                      {rej.detail}
                    </div>
                    <div style={{ color: 'var(--text-secondary)' }}>
                      {rej.similarity > 0
                        ? `${t('scenariosPage.hitSimilarity', { value: Math.round(rej.similarity * 100) })}`
                        : ''}
                      {rej.similarity > 0 && rej.confidence > 0 ? ' · ' : ''}
                      {rej.confidence > 0
                        ? `${t('scenariosPage.hitConfidence', { value: Math.round(rej.confidence * 100) })}`
                        : ''}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  )
}

// describeWhen собирает человеческую строку условий сценария для списка:
// «номера … · цвет … · камеры … · время …».
function describeWhen(
  rule: SecurityRule,
  t: (key: string, opts?: any) => string,
  cameraName: (id: string) => string,
  userName: (id: string) => string,
  faceName: (id: string) => string,
): string {
  const parts: string[] = []
  if (rule.speech_patterns && rule.speech_patterns.length > 0) {
    parts.push(`${t('scenariosPage.speechWords')}: ${rule.speech_patterns.join(', ')}`)
  }
  if (rule.require_face_sec && rule.require_face_sec > 0) {
    parts.push(t('scenariosPage.faceConfirmShort', { value: rule.require_face_sec }))
  }
  if (rule.plate_patterns.length > 0) {
    parts.push(`${t('scenariosPage.plates')}: ${rule.plate_patterns.join(', ')}`)
  }
  if (rule.colors.length > 0) {
    parts.push(`${t('scenariosPage.colors')}: ${rule.colors
      .map((c) => t(`scenariosPage.color_${c}`, { defaultValue: c })).join(', ')}`)
  }
  if (rule.object_classes.length > 0 && !rule.plate_patterns.length) {
    parts.push(`${t('scenariosPage.classes')}: ${rule.object_classes
      .map((c) => (c === 'plate' ? t('eventsPage.classPlate') : c)).join(', ')}`)
  }
  if (rule.match_types.length > 0) {
    // У сценариев по СКУД в этом же поле лежат условия доступа, а не
    // результат справочника: подписи и заголовок у них свои.
    const acs = rule.source === 'acs'
    parts.push(`${acs ? t('securityPage.ruleAcsConditions') : t('scenariosPage.matchTypes')}: ${rule.match_types
      .map((m) => (acs
        ? t(`securityPage.ruleAcs_${m}`, { defaultValue: m })
        : t(`scenariosPage.matchType_${m}`, { defaultValue: m }))).join(', ')}`)
  }
  if (rule.user_ids.length > 0) {
    parts.push(`${t('scenariosPage.users')}: ${rule.user_ids.map(userName).join(', ')}`)
  }
  if (rule.face_ids.length > 0) {
    parts.push(`${t('scenariosPage.faces')}: ${rule.face_ids.map(faceName).join(', ')}`)
  }
  if (rule.min_similarity > 0) {
    parts.push(`${t('scenariosPage.minSimilarity')} ≥ ${Math.round(rule.min_similarity * 100)}%`)
  }
  if (rule.min_confidence > 0) {
    parts.push(`${t('scenariosPage.minConfidence')} ≥ ${Math.round(rule.min_confidence * 100)}%`)
  }
  if (rule.directions.length > 0) {
    parts.push(`${t('scenariosPage.directions')}: ${rule.directions
      .map((d) => t(`scenariosPage.direction_${d}`, { defaultValue: d })).join(', ')}`)
  }
  if ((rule.min_speed_kmh || 0) > 0 || (rule.max_speed_kmh || 0) > 0) {
    if ((rule.min_speed_kmh || 0) > 0 && (rule.max_speed_kmh || 0) > 0) {
      parts.push(`${t('scenariosPage.speedRange')}: ${rule.min_speed_kmh}–${rule.max_speed_kmh} км/ч`)
    } else if ((rule.min_speed_kmh || 0) > 0) {
      parts.push(`${t('scenariosPage.speedRange')}: ≥ ${rule.min_speed_kmh} км/ч`)
    } else {
      parts.push(`${t('scenariosPage.speedRange')}: ≤ ${rule.max_speed_kmh} км/ч`)
    }
  }
  if (rule.camera_ids.length > 0) {
    parts.push(`${t('scenariosPage.cameras')}: ${rule.camera_ids.map(cameraName).join(', ')}`)
  }
  if (rule.weekdays.length > 0) {
    parts.push(rule.weekdays.map((d) => {
      const day = DAYS.find((x) => x.n === d)
      return day ? t(`scenariosPage.day_${day.key}`) : String(d)
    }).join(', '))
  }
  if (rule.time_from && rule.time_to) {
    parts.push(`${rule.time_from}–${rule.time_to}`)
  }
  if (parts.length === 0) {
    parts.push(t('scenariosPage.anyEvent'))
  }
  return parts.join(' · ')
}
