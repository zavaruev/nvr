import { useCallback, useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  ShieldCheck, ShieldOff, ShieldAlert, Plus, Trash2, Loader2, Save, Camera,
} from 'lucide-react'
import {
  acsAPI, camerasAPI, securityAPI, securityRulesAPI, securitySchedulesAPI,
  speakAPI, triggersAPI,
  type ACSController, type Camera as CameraInfo, type SecurityMode, type SecurityOverview, type SecurityRule,
  type SecuritySchedule, type SecurityZone, type TriggerSource, type TTSVoice,
} from '../api/client'
import { useToast } from '../context/ToastContext'
import { usePermissions } from '../context/PermissionsContext'

/**
 * Страница «Охрана»: режим, зоны и журнал переключений.
 *
 * Режим — состояние объекта, а не настройка камеры. Поэтому переключение
 * отдельной кнопкой с подтверждением причины, а состав зон правит только
 * администратор: ошибка в зоне периметра оставит часть объекта без охраны,
 * и заметить это можно будет только ночью.
 */
export default function SecurityPage() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const { can } = usePermissions()

  const [data, setData] = useState<SecurityOverview | null>(null)
  const [cameras, setCameras] = useState<CameraInfo[]>([])
  // Контроллеры СКУД нужны, чтобы привязать дверь к зоне: событие доступа
  // может прийти без камеры, и без контроллера зона его не увидит.
  const [controllers, setControllers] = useState<ACSController[]>([])
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState(false)

  // Черновик зоны: редактируется в карточке, сохраняется отдельной кнопкой.
  const [zoneDraft, setZoneDraft] = useState<SecurityZone | null>(null)

  const canManage = can('security.manage')
  const canControl = can('security.control')

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const [ov, cams, ctrls] = await Promise.all([
        securityAPI.overview(),
        camerasAPI.list(),
        // СКУД необязателен: установка без контроллеров — обычное дело.
        acsAPI.listControllers().catch(() => ({ data: [] as ACSController[] })),
      ])
      setData(ov.data)
      setCameras(cams.data ?? [])
      setControllers(ctrls.data ?? [])
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [error, t])

  useEffect(() => {
    void load()
  }, [load])

  const modeName = useCallback(
    (code: string) => {
      const m = data?.modes.find((x) => x.code === code)
      return m?.name || code
    },
    [data],
  )

  const switchMode = useCallback(
    async (mode: SecurityMode) => {
      if (busy) return
      // Причина необязательна, но попадает в журнал: без неё через месяц
      // никто не вспомнит, почему охрану сняли именно в этот момент.
      const reason = window.prompt(
        t('securityPage.reasonPrompt', { mode: mode.name }),
        '',
      )
      if (reason === null) return
      setBusy(true)
      try {
        const res = await securityAPI.setMode(mode.code, reason)
        setData(res.data)
        success(t('securityPage.modeChanged', { mode: mode.name }))
      } catch (e: any) {
        error(e?.response?.data?.error || t('securityPage.modeFailed'))
      } finally {
        setBusy(false)
      }
    },
    [busy, error, success, t],
  )

  const openZone = useCallback((zone?: SecurityZone) => {
    setZoneDraft(
      zone ?? {
        id: 'new',
        name: '',
        perimeter: false,
        description: '',
        camera_ids: [],
        controller_ids: [],
        active: true,
        created_at: '',
      },
    )
  }, [])

  const saveZone = useCallback(async () => {
    if (!zoneDraft) return
    if (!zoneDraft.name.trim()) {
      error(t('securityPage.zoneNameRequired'))
      return
    }
    setBusy(true)
    try {
      await securityAPI.saveZone(zoneDraft.id, {
        name: zoneDraft.name.trim(),
        perimeter: zoneDraft.perimeter,
        description: zoneDraft.description,
        camera_ids: zoneDraft.camera_ids,
        controller_ids: zoneDraft.controller_ids,
        active: zoneDraft.active,
      })
      setZoneDraft(null)
      await load()
      success(t('securityPage.zoneSaved'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.zoneFailed'))
    } finally {
      setBusy(false)
    }
  }, [error, load, success, t, zoneDraft])

  const removeZone = useCallback(
    async (zone: SecurityZone) => {
      if (!window.confirm(t('securityPage.zoneDeleteConfirm', { name: zone.name }))) {
        return
      }
      try {
        await securityAPI.removeZone(zone.id)
        await load()
        success(t('securityPage.zoneDeleted'))
      } catch (e: any) {
        error(e?.response?.data?.error || t('securityPage.zoneFailed'))
      }
    },
    [error, load, success, t],
  )

  const armedCount = data?.armed_camera_ids.length ?? 0
  const current = data?.modes.find((m) => m.code === data.state.mode_code)

  // Камеры зоны показываем плиткой: так видно, что в охране, без перехода
  // в раздел «Камеры».
  const cameraName = useMemo(() => {
    const map = new Map(cameras.map((c) => [c.id, c.name]))
    return (id: string) => map.get(id) || id.slice(0, 8)
  }, [cameras])

  if (loading && !data) {
    return (
      <div style={{ display: 'flex', justifyContent: 'center', padding: 40 }}>
        <Loader2 size={22} className="spin" />
      </div>
    )
  }

  return (
    <div>
      <div className="page-header">
        <div>
          <h1 style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <ShieldCheck size={22} />
            {t('securityPage.title')}
          </h1>
          <p>{t('securityPage.subtitle')}</p>
        </div>
      </div>

      {/* Текущий режим: главное, что должно быть видно с первого взгляда. */}
      <div
        className="card"
        style={{
          padding: 16,
          marginBottom: 16,
          borderLeft: `4px solid ${current?.level === 'alarm'
            ? 'var(--danger)'
            : armedCount > 0 ? 'var(--success)' : 'var(--border)'}`,
        }}
      >
        <div style={{ display: 'flex', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
          <div>
            <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
              {armedCount > 0 ? <ShieldAlert size={18} /> : <ShieldOff size={18} />}
              <strong style={{ fontSize: 17 }}>{modeName(data?.state.mode_code ?? '')}</strong>
              <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {t('securityPage.armedCameras', { count: armedCount })}
              </span>
            </div>
            <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 6 }}>
              {t('securityPage.changed', {
                when: data?.state.changed_at
                  ? new Date(data.state.changed_at).toLocaleString()
                  : '—',
                by: data?.state.changed_by || '—',
              })}
              {data?.state.reason ? ` · ${data.state.reason}` : ''}
            </div>
          </div>

          {canControl && (
            <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
              {(data?.modes ?? [])
                .filter((m) => m.system || m.zone_ids.length > 0)
                .map((m) => (
                  <button
                    key={m.code}
                    className={`btn btn-sm ${m.code === data?.state.mode_code ? 'btn-primary' : 'btn-outline'}`}
                    disabled={busy || m.code === data?.state.mode_code}
                    onClick={() => void switchMode(m)}
                  >
                    {m.name}
                  </button>
                ))}
            </div>
          )}
        </div>
      </div>

      {/* Зоны */}
      <div className="card" style={{ padding: 16, marginBottom: 16 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
          <h4 style={{ fontSize: 14, fontWeight: 600 }}>{t('securityPage.zonesTitle')}</h4>
          {canManage && (
            <button className="btn btn-outline btn-sm" onClick={() => openZone()}>
              <Plus size={14} />
              {t('securityPage.addZone')}
            </button>
          )}
        </div>

        {(data?.zones ?? []).length === 0 ? (
          <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
            {t('securityPage.zonesEmpty')}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            {(data?.zones ?? []).map((z) => (
              <div
                key={z.id}
                style={{
                  border: '1px solid var(--border)', borderRadius: 8, padding: 10,
                  opacity: z.active ? 1 : 0.55,
                }}
              >
                <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                  <div>
                    <strong style={{ fontSize: 14 }}>{z.name}</strong>
                    {z.perimeter && (
                      <span style={{ marginLeft: 8, fontSize: 11, padding: '2px 6px', borderRadius: 8, background: 'rgba(255,170,0,0.15)' }}>
                        {t('securityPage.perimeter')}
                      </span>
                    )}
                    <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                      {z.description || t('securityPage.noDescription')}
                    </div>
                  </div>
                  {canManage && (
                    <div style={{ display: 'flex', gap: 6 }}>
                      <button className="btn btn-outline btn-sm" onClick={() => openZone(z)}>
                        <Save size={13} />
                        {t('securityPage.edit')}
                      </button>
                      <button
                        className="btn btn-outline btn-sm"
                        style={{ color: 'var(--danger)' }}
                        onClick={() => void removeZone(z)}
                      >
                        <Trash2 size={13} />
                      </button>
                    </div>
                  )}
                </div>
                <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', marginTop: 8 }}>
                  {z.camera_ids.length === 0 ? (
                    <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                      {t('securityPage.zoneNoCameras')}
                    </span>
                  ) : (
                    z.camera_ids.map((id) => (
                      <span
                        key={id}
                        style={{
                          display: 'inline-flex', alignItems: 'center', gap: 4,
                          fontSize: 11, padding: '2px 8px', borderRadius: 10,
                          background: 'rgba(0,0,0,0.05)',
                          color: data?.armed_camera_ids.includes(id)
                            ? 'var(--success)' : 'var(--text-secondary)',
                        }}
                      >
                        <Camera size={11} />
                        {cameraName(id)}
                      </span>
                    ))
                  )}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* Редактор зоны */}
      {zoneDraft && (
        <div className="card" style={{ padding: 16, marginBottom: 16 }}>
          <h4 style={{ fontSize: 14, fontWeight: 600, marginBottom: 10 }}>
            {zoneDraft.id === 'new' ? t('securityPage.addZone') : t('securityPage.editZone')}
          </h4>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <input
              className="input"
              value={zoneDraft.name}
              onChange={(e) => setZoneDraft({ ...zoneDraft, name: e.target.value })}
              placeholder={t('securityPage.zoneName')}
            />
            <input
              className="input"
              value={zoneDraft.description}
              onChange={(e) => setZoneDraft({ ...zoneDraft, description: e.target.value })}
              placeholder={t('securityPage.zoneDescription')}
            />
            <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13 }}>
              <input
                type="checkbox"
                checked={zoneDraft.perimeter}
                onChange={(e) => setZoneDraft({ ...zoneDraft, perimeter: e.target.checked })}
              />
              {t('securityPage.zonePerimeterHint')}
            </label>
            <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13 }}>
              <input
                type="checkbox"
                checked={zoneDraft.active}
                onChange={(e) => setZoneDraft({ ...zoneDraft, active: e.target.checked })}
              />
              {t('securityPage.zoneActive')}
            </label>

            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
                {t('securityPage.zoneCameras')}
              </div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', maxHeight: 200, overflow: 'auto' }}>
                {cameras.map((c) => {
                  const on = zoneDraft.camera_ids.includes(c.id)
                  return (
                    <button
                      key={c.id}
                      className={`btn btn-sm ${on ? 'btn-primary' : 'btn-outline'}`}
                      style={{ fontSize: 12 }}
                      onClick={() =>
                        setZoneDraft({
                          ...zoneDraft,
                          camera_ids: on
                            ? zoneDraft.camera_ids.filter((id) => id !== c.id)
                            : [...zoneDraft.camera_ids, c.id],
                        })
                      }
                    >
                      {c.name}
                    </button>
                  )
                })}
              </div>
            </div>

            <div>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
                {t('securityPage.zoneControllers')}
              </div>
              {controllers.length === 0 ? (
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                  {t('securityPage.zoneNoControllers')}
                </div>
              ) : (
                <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                  {controllers.map((c) => {
                    const on = zoneDraft.controller_ids.includes(c.id)
                    return (
                      <button
                        key={c.id}
                        className={`btn btn-sm ${on ? 'btn-primary' : 'btn-outline'}`}
                        style={{ fontSize: 12 }}
                        onClick={() =>
                          setZoneDraft({
                            ...zoneDraft,
                            controller_ids: on
                              ? zoneDraft.controller_ids.filter((id) => id !== c.id)
                              : [...zoneDraft.controller_ids, c.id],
                          })
                        }
                      >
                        {c.name}
                      </button>
                    )
                  })}
                </div>
              )}
            </div>

            <div style={{ display: 'flex', gap: 8 }}>
              <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void saveZone()}>
                {busy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
                {t('securityPage.save')}
              </button>
              <button className="btn btn-outline btn-sm" onClick={() => setZoneDraft(null)}>
                {t('securityPage.cancel')}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Расписание: автоматическое переключение режима по времени */}
      <SchedulesCard modes={data?.modes ?? []} canManage={canManage} />

      {/* Правила: условие события → действия */}
      <RulesCard
        modes={data?.modes ?? []}
        zones={data?.zones ?? []}
        cameras={cameras}
        canManage={canManage}
      />

      {/* Внешние сигналы (ворота, шлейф, Home Assistant) */}
      <TriggersCard cameras={cameras} canManage={canManage} />

      {/* Журнал переключений */}
      <LogCard modes={data?.modes ?? []} />
    </div>
  )
}

/** Журнал переключений: отдельным компонентом, чтобы страница не разрасталась. */
function LogCard({ modes }: { modes: SecurityMode[] }) {
  const { t } = useTranslation()
  const [items, setItems] = useState<Awaited<ReturnType<typeof securityAPI.log>>['data']['items']>([])

  useEffect(() => {
    void securityAPI.log(50).then((r) => setItems(r.data.items ?? [])).catch(() => {})
  }, [modes])

  const name = (code: string) => modes.find((m) => m.code === code)?.name || code

  return (
    <div className="card" style={{ padding: 16 }}>
      <h4 style={{ fontSize: 14, fontWeight: 600, marginBottom: 10 }}>
        {t('securityPage.logTitle')}
      </h4>
      {items.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('securityPage.logEmpty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
          {items.map((item) => (
            <div
              key={item.id}
              style={{
                display: 'flex', gap: 10, fontSize: 12, padding: '4px 0',
                borderBottom: '1px solid var(--border)',
              }}
            >
              <span style={{ color: 'var(--text-secondary)', minWidth: 150 }}>
                {new Date(item.changed_at).toLocaleString()}
              </span>
              <span style={{ flex: 1 }}>
                {name(item.previous)} → <strong>{name(item.mode_code)}</strong>
                {item.reason ? ` · ${item.reason}` : ''}
              </span>
              <span style={{ color: 'var(--text-secondary)' }}>
                {item.changed_by_name
                  || (item.changed_by === 'schedule'
                    ? t('securityPage.changedBySchedule')
                    : item.changed_by)}
              </span>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

/**
 * Внешние сигналы: «открылись ворота», шлейф, событие Home Assistant.
 *
 * Адрес приёма и секрет показываются один раз после создания источника:
 * секрет в базе лежит, но обратно в интерфейс не отдаётся — иначе он
 * оказался бы в каждом ответе API и в кэше браузера.
 */
function TriggersCard({ cameras, canManage }: { cameras: CameraInfo[]; canManage: boolean }) {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const [items, setItems] = useState<TriggerSource[]>([])
  const [draft, setDraft] = useState<null | {
    code: string; name: string; keys: string; camera_ids: string[]
    pre_sec: number; post_sec: number; active: boolean
  }>(null)
  const [fresh, setFresh] = useState<TriggerSource | null>(null)
  const [busy, setBusy] = useState(false)

  const load = useCallback(async () => {
    try {
      const res = await triggersAPI.list()
      setItems(res.data.sources ?? [])
    } catch {
      // Раздел необязательный: без источников охрана работает как раньше.
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const save = async () => {
    if (!draft) return
    if (!draft.name.trim()) {
      error(t('securityPage.triggerNameRequired'))
      return
    }
    setBusy(true)
    try {
      const res = await triggersAPI.save(draft.code || 'new', {
        code: draft.code || undefined,
        name: draft.name.trim(),
        keys: draft.keys.split(',').map((k) => k.trim()).filter(Boolean),
        camera_ids: draft.camera_ids,
        pre_sec: draft.pre_sec,
        post_sec: draft.post_sec,
        active: draft.active,
      })
      setDraft(null)
      // Секрет приходит только сейчас — показываем сразу, пока он есть.
      if (res.data.secret) setFresh(res.data)
      await load()
      success(t('securityPage.triggerSaved'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.triggerFailed'))
    } finally {
      setBusy(false)
    }
  }

  const remove = async (item: TriggerSource) => {
    if (!window.confirm(t('securityPage.triggerDeleteConfirm', { name: item.name }))) return
    try {
      await triggersAPI.remove(item.code)
      await load()
      success(t('securityPage.triggerDeleted'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.triggerFailed'))
    }
  }

  return (
    <div className="card" style={{ padding: 16, marginBottom: 16 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
        <h4 style={{ fontSize: 14, fontWeight: 600 }}>{t('securityPage.triggersTitle')}</h4>
        {canManage && (
          <button
            className="btn btn-outline btn-sm"
            onClick={() => setDraft({
              code: '', name: '', keys: '', camera_ids: [], pre_sec: 5, post_sec: 30, active: true,
            })}
          >
            <Plus size={14} />
            {t('securityPage.triggerAdd')}
          </button>
        )}
      </div>

      <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 10 }}>
        {t('securityPage.triggersHint')}
      </div>

      {items.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('securityPage.triggersEmpty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {items.map((item) => (
            <div key={item.id} style={{ border: '1px solid var(--border)', borderRadius: 8, padding: 10 }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                <div>
                  <strong style={{ fontSize: 14 }}>{item.name}</strong>
                  <span style={{ marginLeft: 8, fontSize: 11, color: 'var(--text-secondary)' }}>
                    /hooks/{item.code}
                  </span>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                    {t('securityPage.triggerMeta', {
                      keys: item.keys.length ? item.keys.join(', ') : t('securityPage.triggerAnyKey'),
                      cameras: item.camera_ids.length,
                      pre: item.pre_sec,
                      post: item.post_sec,
                      count: item.count,
                    })}
                  </div>
                  {item.last_at && (
                    <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                      {t('securityPage.triggerLast', { when: new Date(item.last_at).toLocaleString() })}
                    </div>
                  )}
                </div>
                {canManage && (
                  <div style={{ display: 'flex', gap: 6 }}>
                    <button
                      className="btn btn-outline btn-sm"
                      onClick={() => setDraft({
                        code: item.code,
                        name: item.name,
                        keys: item.keys.join(', '),
                        camera_ids: item.camera_ids,
                        pre_sec: item.pre_sec,
                        post_sec: item.post_sec,
                        active: item.active,
                      })}
                    >
                      <Save size={13} />
                      {t('securityPage.edit')}
                    </button>
                    <button
                      className="btn btn-outline btn-sm"
                      style={{ color: 'var(--danger)' }}
                      onClick={() => void remove(item)}
                    >
                      <Trash2 size={13} />
                    </button>
                  </div>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {fresh?.secret && (
        <div style={{ marginTop: 12, padding: 12, borderRadius: 8, background: 'rgba(80,200,120,0.08)' }}>
          <div style={{ fontSize: 13, fontWeight: 600, marginBottom: 6 }}>
            {t('securityPage.triggerSecretTitle')}
          </div>
          <div style={{ fontSize: 12, marginBottom: 6 }}>{t('securityPage.triggerSecretHint')}</div>
          <code style={{ display: 'block', fontSize: 12, wordBreak: 'break-all', marginBottom: 8 }}>
            {fresh.secret}
          </code>
          <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 4 }}>
            {t('securityPage.triggerExample')}
          </div>
          <code style={{ display: 'block', fontSize: 11, whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>
            {`curl -X POST http://<сервер>:8080/api/v1/hooks/${fresh.code} \\
  -H 'Content-Type: application/json' \\
  -H "X-NVR-Signature: sha256=$(printf '%s' '{"key":"gate_open"}' | openssl dgst -sha256 -hmac '${fresh.secret}' -hex | sed 's/^.* //')" \\
  -d '{"key":"gate_open","note":"Калитка"}'`}
          </code>
        </div>
      )}

      {draft && (
        <div style={{ marginTop: 12, paddingTop: 12, borderTop: '1px solid var(--border)', display: 'flex', flexDirection: 'column', gap: 10 }}>
          <input
            className="input"
            placeholder={t('securityPage.triggerName')}
            value={draft.name}
            onChange={(e) => setDraft({ ...draft, name: e.target.value })}
          />
          <input
            className="input"
            placeholder={t('securityPage.triggerKeys')}
            value={draft.keys}
            onChange={(e) => setDraft({ ...draft, keys: e.target.value })}
          />
          <div style={{ display: 'flex', gap: 10, alignItems: 'center', flexWrap: 'wrap', fontSize: 13 }}>
            <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
              {t('securityPage.triggerPre')}
              <input
                className="input" type="number" min={0} max={120} style={{ width: 80 }}
                value={draft.pre_sec}
                onChange={(e) => setDraft({ ...draft, pre_sec: Number(e.target.value) })}
              />
            </label>
            <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
              {t('securityPage.triggerPost')}
              <input
                className="input" type="number" min={1} max={300} style={{ width: 80 }}
                value={draft.post_sec}
                onChange={(e) => setDraft({ ...draft, post_sec: Number(e.target.value) })}
              />
            </label>
            <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
              <input
                type="checkbox"
                checked={draft.active}
                onChange={(e) => setDraft({ ...draft, active: e.target.checked })}
              />
              {t('securityPage.triggerActive')}
            </label>
          </div>

          <div>
            <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
              {t('securityPage.triggerCameras')}
            </div>
            <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', maxHeight: 160, overflow: 'auto' }}>
              {cameras.map((c) => {
                const on = draft.camera_ids.includes(c.id)
                return (
                  <button
                    key={c.id}
                    className={`btn btn-sm ${on ? 'btn-primary' : 'btn-outline'}`}
                    style={{ fontSize: 12 }}
                    onClick={() => setDraft({
                      ...draft,
                      camera_ids: on
                        ? draft.camera_ids.filter((id) => id !== c.id)
                        : [...draft.camera_ids, c.id],
                    })}
                  >
                    {c.name}
                  </button>
                )
              })}
            </div>
          </div>

          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void save()}>
              {busy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
              {t('securityPage.save')}
            </button>
            <button className="btn btn-outline btn-sm" onClick={() => setDraft(null)}>
              {t('securityPage.cancel')}
            </button>
          </div>
        </div>
      )}
    </div>
  )
}

/**
 * Правила охраны: условие события → действия.
 *
 * Форма намеренно простая: одна строка условия и набор галочек действий.
 * Полноценный конструктор условий был бы неподъёмным для оператора, а
 * типовые правила (ночью человек → запись и озвучка) настраиваются за минуту.
 */
function RulesCard({ modes, zones, cameras, canManage }: {
  modes: SecurityMode[]
  zones: SecurityZone[]
  cameras: CameraInfo[]
  canManage: boolean
}) {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const [items, setItems] = useState<SecurityRule[]>([])
  const [draft, setDraft] = useState<SecurityRule | null>(null)
  const [busy, setBusy] = useState(false)
  // Голоса синтеза речи. Список статический и общий: запрашиваем один раз
  // при открытии карточки, ошибку глотаем — без него останется голос
  // по умолчанию, и правило всё равно сохранится.
  const [voices, setVoices] = useState<TTSVoice[]>([])

  useEffect(() => {
    speakAPI
      .voices()
      .then((res) => setVoices(res.data.voices ?? []))
      .catch(() => {})
  }, [])

  // Контроллеры СКУД — для действия «открыть дверь»: свой номер подъехал
  // к воротам — ворота открываются без оператора. Список грузим один раз
  // при показе карточки; ошибка глотается, действие тогда просто не выбрать.
  const [controllers, setControllers] = useState<ACSController[]>([])
  const [doors, setDoors] = useState<{ id: string; name: string }[]>([])
  // Текст заголовков HTTP-действия — отдельным состоянием: разбор
  // «Имя: значение» происходит на каждое нажатие, и недописанная строка
  // без двоеточия не должна выкидывать введённое из поля.
  const [headersText, setHeadersText] = useState('')

  useEffect(() => {
    acsAPI.listControllers()
      .then((res) => setControllers(res.data ?? []))
      .catch(() => {})
  }, [])

  // Двери выбранного контроллера: у каждого вендора своя нумерация, и
  // угадывать «1» или «2» нельзя.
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

  const load = useCallback(async () => {
    try {
      const res = await securityRulesAPI.list()
      setItems(res.data.rules ?? [])
    } catch {
      // Раздел необязательный: без правил охрана работает как режим.
    }
  }, [])

  useEffect(() => { void load() }, [load])

  const save = async () => {
    if (!draft) return
    if (!draft.name.trim()) {
      error(t('securityPage.ruleNameRequired'))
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
        // Шаблоны слов едут обратно тем же значением: их правит страница
        // «Сценарии», и сохранение из «Охраны» не должно их стирать.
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
        weekdays: draft.weekdays,
        time_from: draft.time_from,
        time_to: draft.time_to,
        actions: draft.actions,
        cooldown_sec: draft.cooldown_sec,
        active: draft.active,
      })
      setDraft(null)
      await load()
      success(t('securityPage.ruleSaved'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.ruleFailed'))
    } finally {
      setBusy(false)
    }
  }

  const remove = async (rule: SecurityRule) => {
    if (!window.confirm(t('securityPage.ruleDeleteConfirm', { name: rule.name }))) return
    try {
      await securityRulesAPI.remove(rule.id)
      await load()
      success(t('securityPage.ruleDeleted'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.ruleFailed'))
    }
  }

  const empty = (): SecurityRule => ({
    id: '', name: '', mode_codes: [], zone_ids: [], source: 'detection',
    object_classes: [], match_types: [],
    plate_patterns: [], speech_patterns: [], require_face_sec: 0, plate_cooldown_sec: 0, any_mode: false,
    camera_ids: [], colors: [], directions: [], user_ids: [], face_ids: [], weekdays: [], time_from: '', time_to: '',
    // Пороги уверенности задаются на странице «Сценарии»: здесь они только
    // едут обратно тем же значением, иначе сохранение из «Охраны» стёрло бы
    // порог, выставленный в сценарии.
    min_similarity: 0, min_confidence: 0,
    actions: { record: { pre_sec: 10, post_sec: 30 } },
    cooldown_sec: 60, active: true, created_at: '',
  })

  // Открытие правила на правку: текст заголовков собираем из его объекта,
  // потому что в форме он редактируется строкой, а не словарём.
  const editRule = (rule: SecurityRule) => {
    setDraft(rule)
    setHeadersText(Object.entries(rule.actions.http?.headers || {})
      .map(([k, v]) => `${k}: ${v}`)
      .join('\n'))
  }

  const toggle = (list: string[], v: string) =>
    list.includes(v) ? list.filter((x) => x !== v) : [...list, v]

  return (
    <div className="card" style={{ padding: 16, marginBottom: 16 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
        <h4 style={{ fontSize: 14, fontWeight: 600 }}>{t('securityPage.rulesTitle')}</h4>
        {canManage && (
          <button className="btn btn-outline btn-sm" onClick={() => { setDraft(empty()); setHeadersText('') }}>
            <Plus size={14} />
            {t('securityPage.ruleAdd')}
          </button>
        )}
      </div>
      <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 10 }}>
        {t('securityPage.rulesHint')}
      </div>

      {items.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('securityPage.rulesEmpty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {items.map((rule) => (
            <div key={rule.id} style={{ border: '1px solid var(--border)', borderRadius: 8, padding: 10, opacity: rule.active ? 1 : 0.55 }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                <div>
                  <strong style={{ fontSize: 14 }}>{rule.name}</strong>
                  <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                    {t('securityPage.ruleMeta', {
                      source: t(`securityPage.ruleSource_${rule.source}`),
                      modes: rule.mode_codes.length
                        ? rule.mode_codes.map((c) => modes.find((m) => m.code === c)?.name || c).join(', ')
                        : t('securityPage.ruleAllModes'),
                      // У правил СКУД вместо классов — условия доступа,
                      // и в списке показываем именно их.
                      classes: rule.source === 'acs'
                        ? (rule.match_types.length
                          ? rule.match_types.map((c) => t(`securityPage.ruleAcs_${c}`, { defaultValue: c })).join(', ')
                          : t('securityPage.ruleAnyClass'))
                        : (rule.object_classes.length
                          ? rule.object_classes.join(', ')
                          : t('securityPage.ruleAnyClass')),
                      cooldown: rule.cooldown_sec,
                    })}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', marginTop: 6, fontSize: 11, color: 'var(--text-secondary)' }}>
                    {rule.actions.record && <span>🎬 {t('securityPage.ruleActRecord')}</span>}
                    {rule.actions.speak && (
                      <span>
                        🔊 {rule.actions.speak.text}
                        {rule.actions.speak.voice
                          ? ` · ${rule.actions.speak.voice}`
                          : ''}
                      </span>
                    )}
                    {rule.actions.notify && <span>🔔 {t('securityPage.ruleActNotify')}</span>}
                    {rule.actions.ptz && <span>🎯 {rule.actions.ptz.preset}</span>}
                    {rule.actions.open_door && <span>🔓 {t('securityPage.ruleActOpenDoor')}</span>}
                    {rule.actions.http && <span>🌐 {rule.actions.http.url}</span>}
                  </div>
                  {rule.plate_patterns.length > 0 && (
                    <div style={{ fontSize: 12, marginTop: 4 }}>
                      🚗 {rule.plate_patterns.join(', ')}
                    </div>
                  )}
                </div>
                {canManage && (
                  <div style={{ display: 'flex', gap: 6 }}>
                    <button className="btn btn-outline btn-sm" onClick={() => editRule(rule)}>
                      <Save size={13} />
                      {t('securityPage.edit')}
                    </button>
                    <button className="btn btn-outline btn-sm" style={{ color: 'var(--danger)' }} onClick={() => void remove(rule)}>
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
        <div style={{ marginTop: 12, paddingTop: 12, borderTop: '1px solid var(--border)', display: 'flex', flexDirection: 'column', gap: 10 }}>
          <input className="input" placeholder={t('securityPage.ruleName')} value={draft.name}
            onChange={(e) => setDraft({ ...draft, name: e.target.value })} />

          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center', fontSize: 13 }}>
            <span style={{ color: 'var(--text-secondary)' }}>{t('securityPage.ruleSource')}</span>
            <select className="input" style={{ maxWidth: 220 }} value={draft.source}
              onChange={(e) => setDraft({ ...draft, source: e.target.value })}>
              <option value="detection">{t('securityPage.ruleSource_detection')}</option>
              <option value="acs">{t('securityPage.ruleSource_acs')}</option>
              <option value="external">{t('securityPage.ruleSource_external')}</option>
            </select>
            <span style={{ color: 'var(--text-secondary)' }}>{t('securityPage.ruleCooldown')}</span>
            <input className="input" type="number" min={0} max={3600} style={{ width: 90 }}
              value={draft.cooldown_sec}
              onChange={(e) => setDraft({ ...draft, cooldown_sec: Number(e.target.value) })} />
            <span style={{ color: 'var(--text-secondary)' }}>{t('securityPage.rulePlateCooldown')}</span>
            <input className="input" type="number" min={0} max={3600} style={{ width: 90 }}
              value={draft.plate_cooldown_sec}
              onChange={(e) => setDraft({ ...draft, plate_cooldown_sec: Number(e.target.value) })} />
          </div>

          {/* Условие по номеру: тот же список, что и для поиска в архиве,
              — через запятую, с «*» в любой части номера. */}
          {draft.source === 'detection' && (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                {t('securityPage.rulePlates')}
              </div>
              <input className="input" style={{ fontSize: 13 }}
                placeholder={t('securityPage.rulePlatesPlaceholder')}
                value={draft.plate_patterns.join(', ')}
                onChange={(e) => setDraft({
                  ...draft,
                  plate_patterns: e.target.value
                    .split(',')
                    .map((s) => s.trim())
                    .filter(Boolean),
                })} />
              <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                {t('securityPage.rulePlatesHint')}
              </div>
            </div>
          )}

          {/* Сценарий по номеру нужен и днём, когда объект снят с охраны:
              открыть ворота своему — не реакция на тревогу. */}
          <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
            <input type="checkbox" checked={draft.any_mode}
              onChange={(e) => setDraft({ ...draft, any_mode: e.target.checked })} />
            {t('securityPage.ruleAnyMode')}
          </label>

          <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('securityPage.ruleModes')}</div>
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
            {modes.filter((m) => m.code !== 'disarmed').map((m) => (
              <button key={m.code} style={{ fontSize: 12 }}
                className={`btn btn-sm ${draft.mode_codes.includes(m.code) ? 'btn-primary' : 'btn-outline'}`}
                onClick={() => setDraft({ ...draft, mode_codes: toggle(draft.mode_codes, m.code) })}>
                {m.name}
              </button>
            ))}
          </div>

          <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('securityPage.ruleZones')}</div>
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
            {zones.map((z) => (
              <button key={z.id} style={{ fontSize: 12 }}
                className={`btn btn-sm ${draft.zone_ids.includes(z.id) ? 'btn-primary' : 'btn-outline'}`}
                onClick={() => setDraft({ ...draft, zone_ids: toggle(draft.zone_ids, z.id) })}>
                {z.name}
              </button>
            ))}
          </div>

          {/* Для источника «СКУД» классов объектов нет — есть условия
              доступа. Они кладутся в то же поле match_types: сервер
              различает их по источнику события. */}
          {draft.source === 'acs' ? (
            <>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('securityPage.ruleAcsConditions')}</div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                {[
                  'unknown_card', 'door_without_access', 'access_denied',
                  'access_granted', 'door_forced', 'exit_button', 'remote_open', 'auth_failed',
                ].map((c) => (
                  <button key={c} style={{ fontSize: 12 }}
                    className={`btn btn-sm ${draft.match_types.includes(c) ? 'btn-primary' : 'btn-outline'}`}
                    onClick={() => setDraft({ ...draft, match_types: toggle(draft.match_types, c) })}>
                    {t(`securityPage.ruleAcs_${c}`)}
                  </button>
                ))}
              </div>
            </>
          ) : (
            <>
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('securityPage.ruleClasses')}</div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                {['person', 'car', 'truck', 'dog', 'plate', 'external'].map((c) => (
                  <button key={c} style={{ fontSize: 12 }}
                    className={`btn btn-sm ${draft.object_classes.includes(c) ? 'btn-primary' : 'btn-outline'}`}
                    onClick={() => setDraft({ ...draft, object_classes: toggle(draft.object_classes, c) })}>
                    {c === 'external' ? t('eventsPage.classExternal')
                      : c === 'plate' ? t('eventsPage.classPlate') : c}
                  </button>
                ))}
              </div>
            </>
          )}

          <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>{t('securityPage.ruleActions')}</div>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
              <input type="checkbox" checked={!!draft.actions.record}
                onChange={(e) => setDraft({
                  ...draft,
                  actions: { ...draft.actions, record: e.target.checked ? { pre_sec: 10, post_sec: 30 } : undefined },
                })} />
              {t('securityPage.ruleActRecord')}
            </label>
            {draft.actions.record && (
              <div style={{ display: 'flex', gap: 10, alignItems: 'center', paddingLeft: 24, fontSize: 12 }}>
                <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
                  {t('securityPage.triggerPre')}
                  <input className="input" type="number" min={0} max={120} style={{ width: 80 }}
                    value={draft.actions.record.pre_sec}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: { ...draft.actions, record: { ...draft.actions.record!, pre_sec: Number(e.target.value) } },
                    })} />
                </label>
                <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
                  {t('securityPage.triggerPost')}
                  <input className="input" type="number" min={1} max={300} style={{ width: 80 }}
                    value={draft.actions.record.post_sec}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: { ...draft.actions, record: { ...draft.actions.record!, post_sec: Number(e.target.value) } },
                    })} />
                </label>
              </div>
            )}

            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
              <input type="checkbox" checked={!!draft.actions.speak}
                onChange={(e) => setDraft({
                  ...draft,
                  actions: { ...draft.actions, speak: e.target.checked ? { text: '' } : undefined },
                })} />
              {t('securityPage.ruleActSpeak')}
            </label>
            {draft.actions.speak && (
              <div style={{ marginLeft: 24, display: 'flex', flexDirection: 'column', gap: 8 }}>
                <input className="input" style={{ fontSize: 13 }}
                  placeholder="Территория под охраной, отойдите"
                  value={draft.actions.speak.text}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: { ...draft.actions, speak: { ...draft.actions.speak!, text: e.target.value } },
                  })} />

                {/* Подсказка и готовые фразы для событий доступа: имя
                    владельца карты приходит из справочника, и вписывать
                    подстановку по памяти незачем. */}
                {draft.source === 'acs' && (
                  <>
                    <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                      {t('securityPage.ruleSpeakAcsHint')}
                    </div>
                    <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                      {[
                        'securityPage.ruleSpeakAcsWelcome',
                        'securityPage.ruleSpeakAcsDenied',
                        'securityPage.ruleSpeakAcsBye',
                      ].map((key) => (
                        <button key={key} className="btn btn-outline btn-sm" style={{ fontSize: 11 }}
                          onClick={() => setDraft({
                            ...draft,
                            actions: {
                              ...draft.actions,
                              speak: { ...draft.actions.speak!, text: t(key) },
                            },
                          })}>
                          {t(key)}
                        </button>
                      ))}
                    </div>
                  </>
                )}

                {/* Камеры: пусто — говорит камера события. Несколько нужны
                    там, где событие приходит с одной камеры, а динамик
                    стоит на другой. */}
                <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                  {t('securityPage.ruleSpeakCameras')}
                </div>
                <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                  {cameras.map((c) => {
                    const on = (draft.actions.speak?.camera_ids || []).includes(c.id)
                    return (
                      <button key={c.id} style={{ fontSize: 12 }}
                        className={`btn btn-sm ${on ? 'btn-primary' : 'btn-outline'}`}
                        onClick={() => setDraft({
                          ...draft,
                          actions: {
                            ...draft.actions,
                            speak: {
                              ...draft.actions.speak!,
                              camera_ids: toggle(draft.actions.speak?.camera_ids || [], c.id),
                            },
                          },
                        })}>
                        {c.name}
                      </button>
                    )
                  })}
                </div>

                {/* Голос: охранные фразы привычнее мужским, объявления —
                    женским. Пустое значение — голос по умолчанию сервера. */}
                <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 12 }}>
                  {t('securityPage.ruleSpeakVoice')}
                  <select
                    className="input"
                    style={{ maxWidth: 220 }}
                    value={draft.actions.speak.voice || ''}
                    onChange={(e) => setDraft({
                      ...draft,
                      actions: {
                        ...draft.actions,
                        speak: { ...draft.actions.speak!, voice: e.target.value },
                      },
                    })}>
                    <option value="">{t('securityPage.ruleSpeakVoiceDefault')}</option>
                    {voices.map((v) => (
                      <option key={v.value} value={v.value}>
                        {v.label}{v.gender === 'female'
                          ? ` · ${t('securityPage.voiceFemale')}`
                          : v.gender === 'male'
                            ? ` · ${t('securityPage.voiceMale')}`
                            : ''}
                      </option>
                    ))}
                  </select>
                </label>

                <div style={{ display: 'flex', gap: 10, alignItems: 'center', flexWrap: 'wrap', fontSize: 12 }}>
                  <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}
                    title={t('securityPage.ruleSpeakRepeatHint')}>
                    {t('securityPage.ruleSpeakRepeat')}
                    <input className="input" type="number" min={1} max={5} style={{ width: 70 }}
                      value={draft.actions.speak.repeat ?? 1}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: {
                          ...draft.actions,
                          speak: { ...draft.actions.speak!, repeat: Number(e.target.value) || 1 },
                        },
                      })} />
                  </label>
                  <label style={{ display: 'flex', gap: 6, alignItems: 'center' }}
                    title={t('securityPage.ruleSpeakDelayHint')}>
                    {t('securityPage.ruleSpeakDelay')}
                    <input className="input" type="number" min={0} max={600} style={{ width: 80 }}
                      value={draft.actions.speak.delay_sec ?? 0}
                      onChange={(e) => setDraft({
                        ...draft,
                        actions: {
                          ...draft.actions,
                          speak: { ...draft.actions.speak!, delay_sec: Number(e.target.value) || 0 },
                        },
                      })} />
                  </label>
                </div>
              </div>
            )}

            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
              <input type="checkbox" checked={!!draft.actions.notify}
                onChange={(e) => setDraft({
                  ...draft,
                  actions: { ...draft.actions, notify: e.target.checked ? {} : undefined },
                })} />
              {t('securityPage.ruleActNotify')}
            </label>

            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
              <input type="checkbox" checked={!!draft.actions.ptz}
                onChange={(e) => setDraft({
                  ...draft,
                  actions: { ...draft.actions, ptz: e.target.checked ? { camera_id: cameras[0]?.id || '', preset: '' } : undefined },
                })} />
              {t('securityPage.ruleActPTZ')}
            </label>
            {draft.actions.ptz && (
              <div style={{ display: 'flex', gap: 8, paddingLeft: 24, flexWrap: 'wrap' }}>
                <select className="input" style={{ maxWidth: 220 }} value={draft.actions.ptz.camera_id}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: { ...draft.actions, ptz: { ...draft.actions.ptz!, camera_id: e.target.value } },
                  })}>
                  {cameras.map((c) => <option key={c.id} value={c.id}>{c.name}</option>)}
                </select>
                <input className="input" style={{ maxWidth: 200 }} placeholder={t('securityPage.rulePTZPreset')}
                  value={draft.actions.ptz.preset}
                  onChange={(e) => setDraft({
                    ...draft,
                    actions: { ...draft.actions, ptz: { ...draft.actions.ptz!, preset: e.target.value } },
                  })} />
              </div>
            )}

            {/* Открыть дверь СКУД: свой номер подъехал к воротам — ворота
                открываются сами. Контроллер и дверь выбираются из списка,
                чтобы номер двери не угадывать по памяти. */}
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
              {t('securityPage.ruleActOpenDoor')}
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

            {/* HTTP-запрос: вызов сервиса Home Assistant, вебхук
                самодельной автоматизации. Подстановки {plate}, {camera},
                {name}, {detail}, {time}, {time_iso}. */}
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
              <input type="checkbox" checked={!!draft.actions.http}
                onChange={(e) => setDraft({
                  ...draft,
                  actions: {
                    ...draft.actions,
                    http: e.target.checked ? { url: '', method: 'POST', body: '' } : undefined,
                  },
                })} />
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
                {/* Заголовки — по строке «Имя: значение»: без Authorization
                    сервис Home Assistant запрос не примет. */}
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
          </div>

          <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 13 }}>
            <input type="checkbox" checked={draft.active}
              onChange={(e) => setDraft({ ...draft, active: e.target.checked })} />
            {t('securityPage.triggerActive')}
          </label>

          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void save()}>
              {busy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
              {t('securityPage.save')}
            </button>
            <button className="btn btn-outline btn-sm" onClick={() => setDraft(null)}>
              {t('securityPage.cancel')}
            </button>
          </div>
        </div>
      )}
    </div>
  )
}

/**
 * Расписание: когда какой режим включается.
 *
 * Интервал через полночь (22:00 → 07:00) — штатный случай, а не ошибка:
 * день недели считается по дню начала интервала. Поэтому в подсказке так
 * и написано — иначе ночную охрану пытаются задать двумя строками.
 */
function SchedulesCard({ modes, canManage }: { modes: SecurityMode[]; canManage: boolean }) {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const [items, setItems] = useState<SecuritySchedule[]>([])
  const [draft, setDraft] = useState<SecuritySchedule | null>(null)
  const [busy, setBusy] = useState(false)

  const load = useCallback(async () => {
    try {
      const res = await securitySchedulesAPI.list()
      setItems(res.data.schedules ?? [])
    } catch {
      // Раздел необязательный: без расписания режим переключают руками.
    }
  }, [])

  useEffect(() => { void load() }, [load])

  // Дни недели в том же порядке, что и в Go: 0 = воскресенье.
  const days = [
    { n: 1, key: 'mon' }, { n: 2, key: 'tue' }, { n: 3, key: 'wed' },
    { n: 4, key: 'thu' }, { n: 5, key: 'fri' }, { n: 6, key: 'sat' },
    { n: 0, key: 'sun' },
  ]

  const empty = (): SecuritySchedule => ({
    id: '', mode_code: modes.find((m) => m.code === 'perimeter')?.code
      || modes[0]?.code || '',
    weekdays: [1, 2, 3, 4, 5, 6, 0],
    start_time: '22:00', end_time: '07:00',
    except_dates: [], priority: 0, active: true, created_at: '',
  })

  const save = async () => {
    if (!draft) return
    if (!draft.mode_code) {
      error(t('securityPage.scheduleModeRequired'))
      return
    }
    setBusy(true)
    try {
      await securitySchedulesAPI.save(draft.id, {
        mode_code: draft.mode_code,
        weekdays: draft.weekdays,
        start_time: draft.start_time,
        end_time: draft.end_time,
        except_dates: draft.except_dates,
        priority: draft.priority,
        active: draft.active,
      })
      setDraft(null)
      await load()
      success(t('securityPage.scheduleSaved'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.scheduleFailed'))
    } finally {
      setBusy(false)
    }
  }

  const remove = async (s: SecuritySchedule) => {
    if (!window.confirm(t('securityPage.scheduleDeleteConfirm', {
      time: `${s.start_time}–${s.end_time}`,
    }))) return
    try {
      await securitySchedulesAPI.remove(s.id)
      await load()
      success(t('securityPage.scheduleDeleted'))
    } catch (e: any) {
      error(e?.response?.data?.error || t('securityPage.scheduleFailed'))
    }
  }

  const modeName = (code: string) => modes.find((m) => m.code === code)?.name || code
  const dayLabel = (n: number) => t(`securityPage.weekday.${days.find((d) => d.n === n)?.key || 'mon'}`)

  return (
    <div className="card" style={{ padding: 16, marginBottom: 16 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
        <div>
          <h4 style={{ fontSize: 14, fontWeight: 600 }}>{t('securityPage.schedulesTitle')}</h4>
          <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
            {t('securityPage.schedulesHint')}
          </div>
        </div>
        {canManage && (
          <button className="btn btn-outline btn-sm" onClick={() => setDraft(empty())}>
            <Plus size={14} />
            {t('securityPage.addSchedule')}
          </button>
        )}
      </div>

      {items.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('securityPage.schedulesEmpty')}
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {items.map((s) => (
            <div
              key={s.id}
              style={{
                display: 'flex', justifyContent: 'space-between', gap: 10,
                alignItems: 'center', flexWrap: 'wrap',
                border: '1px solid var(--border)', borderRadius: 8, padding: 10,
                opacity: s.active ? 1 : 0.55,
              }}
            >
              <div>
                <strong style={{ fontSize: 14 }}>
                  {s.start_time}–{s.end_time} · {modeName(s.mode_code)}
                </strong>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
                  {s.weekdays.length === 7
                    ? t('securityPage.everyDay')
                    : s.weekdays.map(dayLabel).join(', ')}
                  {s.priority !== 0 ? ` · ${t('securityPage.schedulePriority')} ${s.priority}` : ''}
                  {s.except_dates.length > 0
                    ? ` · ${t('securityPage.scheduleExcept')}: ${s.except_dates.join(', ')}`
                    : ''}
                </div>
              </div>
              {canManage && (
                <div style={{ display: 'flex', gap: 6 }}>
                  <button className="btn btn-outline btn-sm" onClick={() => setDraft(s)}>
                    <Save size={13} />
                    {t('securityPage.edit')}
                  </button>
                  <button
                    className="btn btn-outline btn-sm"
                    style={{ color: 'var(--danger)' }}
                    onClick={() => void remove(s)}
                  >
                    <Trash2 size={13} />
                  </button>
                </div>
              )}
            </div>
          ))}
        </div>
      )}

      {draft && (
        <div style={{ marginTop: 12, display: 'flex', flexDirection: 'column', gap: 10 }}>
          <select
            className="input"
            value={draft.mode_code}
            onChange={(e) => setDraft({ ...draft, mode_code: e.target.value })}
          >
            {modes.map((m) => (
              <option key={m.code} value={m.code}>{m.name}</option>
            ))}
          </select>

          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
            <label style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {t('securityPage.scheduleFrom')}
              <input
                className="input"
                type="time"
                value={draft.start_time}
                onChange={(e) => setDraft({ ...draft, start_time: e.target.value })}
              />
            </label>
            <label style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {t('securityPage.scheduleTo')}
              <input
                className="input"
                type="time"
                value={draft.end_time}
                onChange={(e) => setDraft({ ...draft, end_time: e.target.value })}
              />
            </label>
            <label style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
              {t('securityPage.schedulePriority')}
              <input
                className="input"
                type="number"
                value={draft.priority}
                onChange={(e) => setDraft({ ...draft, priority: Number(e.target.value) || 0 })}
              />
            </label>
          </div>

          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
            {days.map((d) => {
              const on = draft.weekdays.includes(d.n)
              return (
                <button
                  key={d.n}
                  className={`btn btn-sm ${on ? 'btn-primary' : 'btn-outline'}`}
                  style={{ fontSize: 12 }}
                  onClick={() =>
                    setDraft({
                      ...draft,
                      weekdays: on
                        ? draft.weekdays.filter((x) => x !== d.n)
                        : [...draft.weekdays, d.n].sort((a, b) => a - b),
                    })
                  }
                >
                  {t(`securityPage.weekday.${d.key}`)}
                </button>
              )
            })}
          </div>

          <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13 }}>
            <input
              type="checkbox"
              checked={draft.active}
              onChange={(e) => setDraft({ ...draft, active: e.target.checked })}
            />
            {t('securityPage.scheduleActive')}
          </label>

          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void save()}>
              {busy ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
              {t('securityPage.save')}
            </button>
            <button className="btn btn-outline btn-sm" onClick={() => setDraft(null)}>
              {t('securityPage.cancel')}
            </button>
          </div>
        </div>
      )}
    </div>
  )
}
