import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useNavigate } from 'react-router-dom'
import {
  archiveAPI, camerasAPI, facesAPI, platesAPI, recognitionAPI, usersAPI, voicesAPI,
  Camera, CameraThreshold, FaceAppearance, KnownFace, KnownPlate, RecognitionSettings,
  SeenPlate, UnknownFaceCluster, VoicePrint,
} from '../api/client'
import { useAsync } from '../hooks/useApi'
import { useToast } from '../context/ToastContext'
import {
  UserPlus, Car, Trash2, Pencil, ShieldAlert, ToggleLeft, ToggleRight, X, Upload,
  Search, RefreshCw, Merge, Mic,
} from 'lucide-react'

// Справочники известных лиц и автомобильных номеров.
//
// Смысл раздела: система сопоставляет обнаруженное лицо или номер со списком,
// и в архиве становится видно не «человек / машина», а «Иванов И.И. / А123ВС77».
// Записи из чёрного списка помечаются как тревожные. Голоса живут здесь же:
// их эталон привязан к той же учётной записи, что и лицо.
type RecognitionTab = 'faces' | 'unknown' | 'plates' | 'voices' | 'seen'

export default function RecognitionPage() {
  const { t } = useTranslation()
  const [tab, setTab] = useState<RecognitionTab>('faces')
  return (
    <div>
      <div className="page-header">
        <div>
          <h1>{t('recognitionPage.title')}</h1>
          <p>{t('recognitionPage.subtitle')}</p>
        </div>
      </div>

      {/* Переключатель разделов: списки похожи, поэтому живут на одной странице */}
      <div style={{ display: 'flex', gap: 8, marginBottom: 16 }}>
        <button
          className={tab === 'faces' ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
          onClick={() => setTab('faces')}
        >
          {t('recognitionPage.tabFaces')}
        </button>
        <button
          className={tab === 'unknown' ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
          onClick={() => setTab('unknown')}
        >
          {t('recognitionPage.tabUnknown')}
        </button>
        <button
          className={tab === 'plates' ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
          onClick={() => setTab('plates')}
        >
          {t('recognitionPage.tabPlates')}
        </button>
        <button
          className={tab === 'voices' ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
          onClick={() => setTab('voices')}
        >
          {t('recognitionPage.tabVoices')}
        </button>
        <button
          className={tab === 'seen' ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
          onClick={() => setTab('seen')}
        >
          {t('recognitionPage.tabSeenPlates')}
        </button>
      </div>

      {tab === 'faces' && <FacesTab />}
      {tab === 'unknown' && <UnknownFacesTab />}
      {tab === 'plates' && <PlatesTab />}
      {tab === 'voices' && <VoicesTab />}
      {tab === 'seen' && <SeenPlatesTab />}

      <RecognitionSettingsPanel />
    </div>
  )
}

/**
 * Дата и время события: «30.11.26, 18:40».
 *
 * По одной дате не понять, было это сегодня утром или неделю назад, а по
 * времени суток оператор узнаёт знакомый эпизод.
 */
function formatDateTime(iso: string): string {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return iso
  return date.toLocaleString(undefined, {
    day: '2-digit',
    month: '2-digit',
    year: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
}

// --- Неопознанные лица ---

/**
 * Лица, которые система видела, но не знает, кто это.
 *
 * Зачем отдельно от справочника. Справочник — это то, что оператор уже
 * завёл; а здесь — то, что накопилось само: кадры с лицами без имени,
 * сгруппированные по похожести. Достаточно назвать группу, и имя
 * закрепится и за прошлыми кадрами этого человека, и за будущими — по
 * вектору лица распознавание начнёт узнавать его само.
 */
function UnknownFacesTab() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const [days, setDays] = useState(30)
  const [naming, setNaming] = useState<string | null>(null)
  const [name, setName] = useState('')
  const [saving, setSaving] = useState(false)
  const { data, loading, refetch } = useAsync<any>(() => facesAPI.unknown(days, 40), [days])

  const clusters: UnknownFaceCluster[] = data?.clusters || []

  const submit = async (cluster: UnknownFaceCluster) => {
    const trimmed = name.trim()
    if (!trimmed) return
    setSaving(true)
    try {
      const res = await facesAPI.nameUnknown({ event_id: cluster.event_id, name: trimmed })
      success(t('recognitionPage.faceNamed', { name: trimmed, count: res.data.matched }))
      setNaming(null)
      setName('')
      refetch()
    } catch {
      error(t('recognitionPage.nameFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <div>
      <div className="card" style={{ display: 'flex', gap: 12, alignItems: 'center', marginBottom: 16 }}>
        <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.unknownHint')}
        </span>
        <div style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 8 }}>
          <span style={{ fontSize: 13 }}>{t('recognitionPage.period')}</span>
          <select
            className="input"
            value={days}
            onChange={(e) => setDays(Number(e.target.value))}
            style={{ fontSize: 13, padding: '4px 8px', width: 'auto' }}
          >
            <option value={1}>{t('recognitionPage.periodDay')}</option>
            <option value={7}>{t('recognitionPage.periodWeek')}</option>
            <option value={30}>{t('recognitionPage.periodMonth')}</option>
          </select>
        </div>
      </div>

      {loading ? (
        <div className="spinner" />
      ) : clusters.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <UserPlus size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('recognitionPage.unknownEmpty')}</p>
          <p style={{ fontSize: 13 }}>{t('recognitionPage.unknownEmptyHint')}</p>
        </div>
      ) : (
        <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(200px, 1fr))', gap: 16 }}>
          {clusters.map((cluster) => (
            <div key={cluster.event_id} className="card" style={{ padding: 0, overflow: 'hidden' }}>
              <img
                src={archiveAPI.snapshotUrl(cluster.event_id)}
                alt=""
                style={{ width: '100%', aspectRatio: '4 / 3', objectFit: 'cover', display: 'block', background: '#000' }}
              />
              <div style={{ padding: 12 }}>
                <div style={{ fontSize: 13, fontWeight: 600 }}>
                  {t('recognitionPage.unknownCount', { count: cluster.count })}
                </div>
                <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 8 }}>
                  {t('recognitionPage.lastSeen', { time: formatDateTime(cluster.last_seen) })}
                </div>
                {naming === cluster.event_id ? (
                  <div style={{ display: 'flex', gap: 6 }}>
                    <input
                      className="input"
                      autoFocus
                      value={name}
                      placeholder={t('recognitionPage.unknownNamePlaceholder')}
                      onChange={(e) => setName(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter') void submit(cluster)
                      }}
                      style={{ fontSize: 13, padding: '4px 8px' }}
                    />
                    <button className="btn btn-primary btn-sm" disabled={saving} onClick={() => void submit(cluster)}>
                      {t('recognitionPage.nameAction')}
                    </button>
                    <button className="btn btn-outline btn-sm" onClick={() => setNaming(null)}>
                      <X size={12} />
                    </button>
                  </div>
                ) : (
                  <button
                    className="btn btn-outline btn-sm"
                    style={{ width: '100%' }}
                    onClick={() => {
                      setNaming(cluster.event_id)
                      setName('')
                    }}
                  >
                    <UserPlus size={12} /> {t('recognitionPage.nameAction')}
                  </button>
                )}
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

// --- Номера, встреченные в кадре ---

/**
 * Номера, которые распознавались за период.
 *
 * Здесь оператор видит, что вообще проезжало, и может записать номер
 * в справочник с именем владельца — имя закрепится и за прошлыми
 * событиями, и за будущими.
 */
function SeenPlatesTab() {
  const { t } = useTranslation()
  const { success, error } = useToast()
  const [days, setDays] = useState(30)
  const [naming, setNaming] = useState<string | null>(null)
  const [owner, setOwner] = useState('')
  const [saving, setSaving] = useState(false)
  const { data, loading, refetch } = useAsync<any>(() => platesAPI.seen(days, 100), [days])

  const plates: SeenPlate[] = data?.plates || []

  const submit = async (plate: SeenPlate) => {
    const trimmed = owner.trim()
    if (!trimmed) return
    setSaving(true)
    try {
      const res = await platesAPI.nameSeen({ plate: plate.plate, owner: trimmed })
      success(t('recognitionPage.plateNamed', { plate: plate.plate, count: res.data.matched }))
      setNaming(null)
      setOwner('')
      refetch()
    } catch {
      error(t('recognitionPage.nameFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <div>
      <div className="card" style={{ display: 'flex', gap: 12, alignItems: 'center', marginBottom: 16 }}>
        <span style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.seenHint')}
        </span>
        <div style={{ marginLeft: 'auto', display: 'flex', alignItems: 'center', gap: 8 }}>
          <span style={{ fontSize: 13 }}>{t('recognitionPage.period')}</span>
          <select
            className="input"
            value={days}
            onChange={(e) => setDays(Number(e.target.value))}
            style={{ fontSize: 13, padding: '4px 8px', width: 'auto' }}
          >
            <option value={1}>{t('recognitionPage.periodDay')}</option>
            <option value={7}>{t('recognitionPage.periodWeek')}</option>
            <option value={30}>{t('recognitionPage.periodMonth')}</option>
          </select>
        </div>
      </div>

      {loading ? (
        <div className="spinner" />
      ) : plates.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <Car size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('recognitionPage.seenEmpty')}</p>
        </div>
      ) : (
        <div className="card">
          <table className="table">
            <thead>
              <tr>
                <th>{t('recognitionPage.colPlate')}</th>
                <th>{t('recognitionPage.colCount')}</th>
                <th>{t('recognitionPage.colLastSeen')}</th>
                <th style={{ width: 320 }} />
              </tr>
            </thead>
            <tbody>
              {plates.map((plate) => (
                <tr key={plate.plate}>
                  <td style={{ fontFamily: 'monospace', fontWeight: 600 }}>{plate.plate}</td>
                  <td>{plate.count}</td>
                  <td style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
                    {formatDateTime(plate.last_seen)}
                  </td>
                  <td>
                    {naming === plate.plate ? (
                      <div style={{ display: 'flex', gap: 6 }}>
                        <input
                          className="input"
                          autoFocus
                          value={owner}
                          placeholder={t('recognitionPage.seenOwnerPlaceholder')}
                          onChange={(e) => setOwner(e.target.value)}
                          onKeyDown={(e) => {
                            if (e.key === 'Enter') void submit(plate)
                          }}
                          style={{ fontSize: 13, padding: '4px 8px' }}
                        />
                        <button className="btn btn-primary btn-sm" disabled={saving} onClick={() => void submit(plate)}>
                          {t('recognitionPage.nameAction')}
                        </button>
                        <button className="btn btn-outline btn-sm" onClick={() => setNaming(null)}>
                          <X size={12} />
                        </button>
                      </div>
                    ) : (
                      <button
                        className="btn btn-outline btn-sm"
                        onClick={() => {
                          setNaming(plate.plate)
                          setOwner('')
                        }}
                      >
                        <Car size={12} /> {t('recognitionPage.nameOwner')}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  )
}

// --- Лица ---

function FacesTab() {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [showDisabled, setShowDisabled] = useState(false)
  const [editing, setEditing] = useState<KnownFace | null>(null)
  const [creating, setCreating] = useState(false)
  // Лицо, для которого открыт список кадров: «где я его видел».
  const [appearancesFor, setAppearancesFor] = useState<KnownFace | null>(null)
  // Лицо, к которому присоединяем дубли: «это тот же человек».
  const [merging, setMerging] = useState<KnownFace | null>(null)

  const { data, loading, refetch } = useAsync<any>(
    () => facesAPI.list(showDisabled),
    [showDisabled],
  )

  const faces: KnownFace[] = data?.faces || []

  const handleDelete = async (f: KnownFace) => {
    if (!confirm(t('recognitionPage.confirmDeleteFace', { name: f.name }))) return
    try {
      await facesAPI.delete(f.id)
      success(t('recognitionPage.entryDeleted'))
      refetch()
    } catch {
      error(t('recognitionPage.deleteRecordFailed'))
    }
  }

  const handleToggle = async (f: KnownFace) => {
    try {
      await facesAPI.update(f.id, { enabled: !f.enabled })
      refetch()
    } catch {
      error(t('recognitionPage.updateFailed'))
    }
  }

  /**
   * Считать биометрию по уже загруженному снимку.
   *
   * Возвращает true при успехе: модалке «где видели» это нужно, чтобы
   * сразу повторить поиск вместо того, чтобы просить оператора закрыть
   * окно и нажать ещё раз.
   */
  const handleCompute = async (f: KnownFace): Promise<boolean> => {
    try {
      const res = await facesAPI.computeEmbedding(f.id)
      if (res.data.has_embedding) {
        success(t('recognitionPage.biometricsDone'))
      } else {
        error(t('recognitionPage.biometricsEmpty'))
      }
      refetch()
      return Boolean(res.data.has_embedding)
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.biometricsFailed'))
      return false
    }
  }

  /** Присоединить дубли к этой записи: события переезжают, дубли удаляются. */
  const handleMerge = async (target: KnownFace, ids: string[]): Promise<boolean> => {
    try {
      const res = await facesAPI.merge(target.id, ids)
      success(t('recognitionPage.mergeDone', {
        count: res.data.merged, events: res.data.matched,
      }))
      refetch()
      return true
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.mergeFailed'))
      return false
    }
  }

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div className="card" style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 16 }}>
        <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer' }}>
          <input type="checkbox" checked={showDisabled} onChange={(e) => setShowDisabled(e.target.checked)} />
          {t('recognitionPage.showDisabled')}
        </label>
        <button className="btn btn-primary btn-sm" onClick={() => setCreating(true)}>
          <UserPlus size={14} /> {t('recognitionPage.addFace')}
        </button>
      </div>

      {faces.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <UserPlus size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('recognitionPage.facesEmpty')}</p>
          <p style={{ fontSize: 13 }}>{t('recognitionPage.facesEmptyHint')}</p>
        </div>
      ) : (
        <FaceGrid
          faces={faces}
          onEdit={setEditing}
          onDelete={handleDelete}
          onToggle={handleToggle}
          onAppearances={setAppearancesFor}
          onCompute={handleCompute}
          onMerge={setMerging}
        />
      )}

      {creating && (
        <FaceModal
          onClose={() => setCreating(false)}
          onSaved={() => { setCreating(false); refetch() }}
        />
      )}
      {editing && (
        <FaceModal
          face={editing}
          onClose={() => setEditing(null)}
          onSaved={() => { setEditing(null); refetch() }}
        />
      )}
      {appearancesFor && (
        <FaceAppearancesModal
          face={appearancesFor}
          onClose={() => setAppearancesFor(null)}
          onCompute={() => handleCompute(appearancesFor)}
        />
      )}
      {merging && (
        <MergeFaceModal
          face={merging}
          faces={faces}
          onClose={() => setMerging(null)}
          onMerge={(ids) => handleMerge(merging, ids)}
        />
      )}
    </div>
  )
}

function FaceGrid({ faces, onEdit, onDelete, onToggle, onAppearances, onCompute, onMerge }: {
  faces: KnownFace[]
  onEdit: (f: KnownFace) => void
  onDelete: (f: KnownFace) => void
  onToggle: (f: KnownFace) => void
  onAppearances: (f: KnownFace) => void
  onCompute: (f: KnownFace) => void
  onMerge: (f: KnownFace) => void
}) {
  const { t } = useTranslation()
  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(220px, 1fr))', gap: 12 }}>
      {faces.map((f) => (
        <div key={f.id} className="card" style={{ padding: 12, opacity: f.enabled ? 1 : 0.55 }}>
          <div style={{ display: 'flex', gap: 12 }}>
            {/* Эталонный снимок отдаёт бэкенд: тег img не умеет слать JWT,
                поэтому эндпоинт открыт и токен не нужен. */}
            <div
              style={{
                width: 64, height: 64, borderRadius: 8, overflow: 'hidden',
                background: 'var(--bg-secondary)', flexShrink: 0,
                display: 'flex', alignItems: 'center', justifyContent: 'center',
              }}
            >
              {f.photo_path ? (
                <img
                  src={facesAPI.photoURL(f.id)}
                  alt={f.name}
                  style={{ width: '100%', height: '100%', objectFit: 'cover' }}
                  onError={(e) => { (e.target as HTMLImageElement).style.display = 'none' }}
                />
              ) : (
                <UserPlus size={24} style={{ opacity: 0.3 }} />
              )}
            </div>

            <div style={{ minWidth: 0, flex: 1 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                <strong style={{ fontSize: 14, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  {f.name}
                </strong>
                {f.is_blocked && <ShieldAlert size={14} style={{ color: 'var(--danger)', flexShrink: 0 }} />}
              </div>
              {f.note && (
                <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '2px 0 0', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  {f.note}
                </p>
              )}
              {/* Пользователь сервера: видно, чьё это лицо и что по нему
                  может сработать сценарий «пришла Катя». */}
              {f.user_name && (
                <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                  👤 {f.user_name}
                </div>
              )}
              {/* Без эмбеддинга лицо не участвует в распознавании — предупреждаем
                  и сразу даём кнопку: снимок уже есть, считать нечего. */}
              {!f.has_embedding && (
                <div style={{
                  display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 6,
                  marginTop: 2,
                }}>
                  <span style={{ fontSize: 11, color: 'var(--warning, #f59e0b)' }}>
                    {t('recognitionPage.noBiometrics')}
                  </span>
                  <button
                    className="btn btn-outline btn-sm"
                    style={{ fontSize: 10, padding: '1px 6px' }}
                    title={t('recognitionPage.computeBiometricsHint')}
                    onClick={() => onCompute(f)}
                  >
                    <RefreshCw size={11} /> {t('recognitionPage.computeBiometrics')}
                  </button>
                </div>
              )}
            </div>
          </div>

          {/* Действия: до пяти кнопок-иконок. Ряд переносится, а сами
              кнопки узкие (.btn-icon) — иначе на колонке 220px они
              вылезали за рамку карточки. */}
          <div style={{
            display: 'flex', flexWrap: 'wrap', gap: 6, marginTop: 10,
            justifyContent: 'flex-end',
          }}>
            <button
              className="btn btn-outline btn-sm btn-icon"
              title={t('recognitionPage.appearancesHint')}
              onClick={() => onAppearances(f)}
            >
              <Search size={13} />
            </button>
            <button
              className="btn btn-outline btn-sm btn-icon"
              title={t('recognitionPage.mergeHint')}
              onClick={() => onMerge(f)}
            >
              <Merge size={13} />
            </button>
            <button className="btn btn-outline btn-sm btn-icon" title={t('recognitionPage.editHint')} onClick={() => onEdit(f)}>
              <Pencil size={13} />
            </button>
            <button className="btn btn-outline btn-sm btn-icon" title={f.enabled ? t('recognitionPage.disableHint') : t('recognitionPage.enableHint')} onClick={() => onToggle(f)}>
              {f.enabled ? <ToggleRight size={13} /> : <ToggleLeft size={13} />}
            </button>
            <button
              className="btn btn-outline btn-sm btn-icon"
              style={{ color: 'var(--danger)', borderColor: 'var(--danger)' }}
              title={t('recognitionPage.deleteHint')}
              onClick={() => onDelete(f)}
            >
              <Trash2 size={13} />
            </button>
          </div>
        </div>
      ))}
    </div>
  )
}

/**
 * Кадры, где модель узнала это лицо.
 *
 * Отвечает на вопрос «когда мы последний раз видели Катю»: список кадров
 * со временем, камерой и сходством. Нажатие на кадр открывает этот момент
 * в архиве — через ту же ссылку с параметрами, что приходят в уведомлениях.
 */
function FaceAppearancesModal({ face, onClose, onCompute }: {
  face: KnownFace
  onClose: () => void
  onCompute: () => Promise<boolean>
}) {
  const { t } = useTranslation()
  const navigate = useNavigate()
  const [days, setDays] = useState(30)
  const [items, setItems] = useState<FaceAppearance[]>([])
  // 409 от сервера означает «биометрия не рассчитана»: показываем
  // объяснение и кнопку, а не пустой список.
  const [needBiometrics, setNeedBiometrics] = useState(false)
  const [loading, setLoading] = useState(true)
  const [computing, setComputing] = useState(false)
  const [err, setErr] = useState('')
  const [reloadKey, setReloadKey] = useState(0)

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    setErr('')
    setNeedBiometrics(false)
    facesAPI.appearances(face.id, days)
      .then((res) => { if (!cancelled) setItems(res.data.items || []) })
      .catch((e: any) => {
        if (cancelled) return
        if (e?.response?.status === 409) {
          setNeedBiometrics(true)
          setItems([])
          return
        }
        setErr(e?.response?.data?.error || t('recognitionPage.appearancesFailed'))
      })
      .finally(() => { if (!cancelled) setLoading(false) })
    return () => { cancelled = true }
  }, [face.id, days, reloadKey, t])

  /** Переход в архив на момент кадра: дата, камера и окно в одну минуту. */
  const openInArchive = (item: FaceAppearance) => {
    const d = new Date(item.timestamp)
    if (Number.isNaN(d.getTime())) return
    const pad = (n: number) => String(n).padStart(2, '0')
    const date = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
    const hhmm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
    const exact = `${hhmm}:${pad(d.getSeconds())}`
    // Конец окна строго позже начала, иначе архив справедливо ругается:
    // минута события — начало, следующая минута — конец. Для 23:59 конец
    // оставляем пустым: это значит «до конца суток».
    const endTotal = d.getHours() * 60 + d.getMinutes() + 1
    const end = endTotal >= 24 * 60
      ? ''
      : `${pad(Math.floor(endTotal / 60))}:${pad(endTotal % 60)}`
    const params = new URLSearchParams({
      date, cameras: item.camera_id, from_time: hhmm, t: exact,
      ...(end ? { to_time: end } : {}),
    })
    navigate(`/recordings?${params.toString()}`)
  }

  const runCompute = async () => {
    setComputing(true)
    const ok = await onCompute()
    setComputing(false)
    if (ok) {
      setNeedBiometrics(false)
      setReloadKey((k) => k + 1)
    }
  }

  return (
    <ModalShell wide title={t('recognitionPage.appearancesTitle', { name: face.name })} onClose={onClose}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 12, color: 'var(--text-secondary)' }}>
        <span>{t('recognitionPage.appearancesPeriod')}</span>
        {[7, 30, 90].map((d) => (
          <button
            key={d}
            className={days === d ? 'btn btn-primary btn-sm' : 'btn btn-outline btn-sm'}
            style={{ padding: '2px 10px', fontSize: 11 }}
            onClick={() => setDays(d)}
          >
            {t('recognitionPage.appearancesDays', { days: d })}
          </button>
        ))}
        <span style={{ marginLeft: 'auto' }}>{t('recognitionPage.appearancesFound', { count: items.length })}</span>
      </div>

      {needBiometrics && (
        <div style={{ fontSize: 13, display: 'grid', gap: 8 }}>
          <span style={{ color: 'var(--warning, #f59e0b)' }}>
            {t('recognitionPage.biometricsNeeded')}
          </span>
          <div>
            <button className="btn btn-primary btn-sm" disabled={computing} onClick={() => void runCompute()}>
              <RefreshCw size={13} /> {computing ? t('common.saving') : t('recognitionPage.computeBiometrics')}
            </button>
          </div>
        </div>
      )}

      {loading && <div className="spinner" />}
      {!loading && err !== '' && (
        <div style={{ fontSize: 13, color: 'var(--danger, #ff453a)' }}>{err}</div>
      )}
      {!loading && !needBiometrics && err === '' && items.length === 0 && (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.appearancesEmpty')}
        </div>
      )}

      {items.length > 0 && (
        <div style={{
          display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(150px, 1fr))',
          gap: 10,
        }}>
          {items.map((item) => (
            <div
              key={item.event_id}
              role="button"
              tabIndex={0}
              onClick={() => openInArchive(item)}
              onKeyDown={(e) => { if (e.key === 'Enter' || e.key === ' ') openInArchive(item) }}
              title={`${item.camera_name} · ${formatDateTime(item.timestamp)}\n${t('recognitionPage.appearancesScore', { score: Math.round(item.score * 100) })}`}
              style={{
                border: '1px solid var(--border)', borderRadius: 8,
                overflow: 'hidden', cursor: 'pointer', textAlign: 'left',
              }}
            >
              <img
                src={archiveAPI.snapshotUrl(item.event_id)}
                alt=""
                style={{ width: '100%', height: 96, objectFit: 'cover', display: 'block', background: '#000' }}
              />
              <div style={{ padding: '5px 7px', fontSize: 11, color: 'var(--text-secondary)', lineHeight: 1.35 }}>
                <div style={{ display: 'flex', justifyContent: 'space-between', gap: 4 }}>
                  <span style={{ color: 'var(--text-primary)', fontWeight: 600 }}>
                    {formatDateTime(item.timestamp)}
                  </span>
                  {/* Сходство рядом с временем: две строки в такую карточку
                      влезают, третья уже обрезается. */}
                  <span>{Math.round(item.score * 100)}%</span>
                </div>
                <div style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  {item.camera_name}
                </div>
              </div>
            </div>
          ))}
        </div>
      )}
    </ModalShell>
  )
}

/**
 * Объединение дублей справочника.
 *
 * Один человек, названный дважды (руками и через «Неопознанные»), — это две
 * записи и события, разложенные по ним. Здесь оператор выбирает, какие
 * записи присоединить к текущей: события переезжают, дубли удаляются.
 * Записи с тем же именем показываются первыми — обычно это и есть дубли.
 */
function MergeFaceModal({ face, faces, onClose, onMerge }: {
  face: KnownFace
  faces: KnownFace[]
  onClose: () => void
  onMerge: (ids: string[]) => Promise<boolean>
}) {
  const { t } = useTranslation()
  const [selected, setSelected] = useState<string[]>([])
  const [busy, setBusy] = useState(false)

  const key = face.name.trim().toLowerCase()
  const others = faces
    .filter((f) => f.id !== face.id)
    .slice()
    .sort((a, b) => {
      const aTwin = a.name.trim().toLowerCase() === key ? 0 : 1
      const bTwin = b.name.trim().toLowerCase() === key ? 0 : 1
      if (aTwin !== bTwin) return aTwin - bTwin
      return a.name.localeCompare(b.name)
    })
  const twins = others.filter((f) => f.name.trim().toLowerCase() === key).length

  const toggle = (id: string) => setSelected((prev) => (
    prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]
  ))

  const run = async () => {
    if (selected.length === 0) return
    setBusy(true)
    const ok = await onMerge(selected)
    setBusy(false)
    if (ok) onClose()
  }

  return (
    <ModalShell title={t('recognitionPage.mergeTitle', { name: face.name })} onClose={onClose} wide>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: 0 }}>
        {t('recognitionPage.mergeIntro')}
      </p>
      {twins > 0 && (
        <p style={{ fontSize: 12, color: 'var(--warning, #f59e0b)', margin: 0 }}>
          {t('recognitionPage.mergeTwins', { count: twins })}
        </p>
      )}

      {others.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.mergeEmpty')}
        </div>
      ) : (
        <div style={{ display: 'grid', gap: 6, maxHeight: '50vh', overflowY: 'auto' }}>
          {others.map((f) => {
            const checked = selected.includes(f.id)
            return (
              <label
                key={f.id}
                style={{
                  display: 'flex', alignItems: 'center', gap: 10, cursor: 'pointer',
                  border: `1px solid ${checked ? 'var(--accent)' : 'var(--border)'}`,
                  borderRadius: 8, padding: 8,
                  opacity: f.enabled ? 1 : 0.6,
                }}
              >
                <input type="checkbox" checked={checked} onChange={() => toggle(f.id)} />
                <span style={{
                  width: 40, height: 40, borderRadius: 6, overflow: 'hidden',
                  background: 'var(--bg-secondary)', flexShrink: 0,
                }}>
                  {f.photo_path && (
                    <img
                      src={facesAPI.photoURL(f.id)}
                      alt=""
                      style={{ width: '100%', height: '100%', objectFit: 'cover' }}
                    />
                  )}
                </span>
                <span style={{ minWidth: 0, flex: 1 }}>
                  <span style={{ display: 'block', fontSize: 13, fontWeight: 600 }}>
                    {f.name}
                  </span>
                  <span style={{
                    display: 'block', fontSize: 11, color: 'var(--text-secondary)',
                    overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                  }}>
                    {f.note ? `${f.note} · ` : ''}
                    {t('recognitionPage.mergeCreated', { date: formatDateTime(f.created_at) })}
                    {f.has_embedding ? '' : ` · ${t('recognitionPage.noBiometrics')}`}
                  </span>
                </span>
              </label>
            )
          })}
        </div>
      )}

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
        <button className="btn btn-outline btn-sm" onClick={onClose}>
          {t('common.cancel')}
        </button>
        <button
          className="btn btn-primary btn-sm"
          disabled={busy || selected.length === 0}
          onClick={() => void run()}
        >
          <Merge size={13} /> {t('recognitionPage.mergeAction', { count: selected.length })}
        </button>
      </div>
    </ModalShell>
  )
}

function FaceModal({ face, onClose, onSaved }: {
  face?: KnownFace
  onClose: () => void
  onSaved: () => void
}) {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [name, setName] = useState(face?.name || '')
  const [note, setNote] = useState(face?.note || '')
  const [isBlocked, setIsBlocked] = useState(face?.is_blocked || false)
  const [photo, setPhoto] = useState<string>('')
  const [saving, setSaving] = useState(false)
  // Привязка лица к учётной записи сервера — так же, как у номера: по ней
  // сценарий понимает «пришла Катя», не перечисляя её в условиях. Список
  // требует права users.manage: без него он пуст и выбор не показывается.
  const [users, setUsers] = useState<{ id: string; username: string }[]>([])
  const [userID, setUserID] = useState(face?.user_id || '')

  useEffect(() => {
    usersAPI.list()
      .then((res) => setUsers((res.data ?? []).map((u) => ({ id: u.id, username: u.username }))))
      .catch(() => setUsers([]))
  }, [])

  const pickPhoto = (file: File) => {
    if (file.size > 8 * 1024 * 1024) {
      error(t('recognitionPage.photoTooBig'))
      return
    }
    const reader = new FileReader()
    reader.onload = () => {
      const result = reader.result as string
      // Отделяем префикс data:image/... — бэкенд ждёт чистый base64
      setPhoto(result.includes(',') ? result.split(',')[1] : result)
    }
    reader.readAsDataURL(file)
  }

  const handleSave = async () => {
    if (!name.trim()) {
      error(t('recognitionPage.nameRequired'))
      return
    }
    setSaving(true)
    try {
      if (face) {
        await facesAPI.update(face.id, {
          name: name.trim(),
          note,
          is_blocked: isBlocked,
          user_id: userID,
          ...(photo ? { photo_base64: photo } : {}),
        })
        success(t('recognitionPage.recordUpdated'))
      } else {
        await facesAPI.create({
          name: name.trim(),
          note,
          is_blocked: isBlocked,
          user_id: userID,
          ...(photo ? { photo_base64: photo } : {}),
        })
        success(t('recognitionPage.faceAdded'))
      }
      onSaved()
    } catch {
      error(t('recognitionPage.saveRecordFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <ModalShell title={face ? t('recognitionPage.editFaceTitle') : t('recognitionPage.newFaceTitle')} onClose={onClose}>
      <Field label={t('recognitionPage.name')}>
        <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder={t('recognitionPage.namePlaceholder')} autoFocus />
      </Field>
      <Field label={t('recognitionPage.note')}>
        <input className="input" value={note} onChange={(e) => setNote(e.target.value)} placeholder={t('recognitionPage.faceNotePlaceholder')} />
      </Field>
      {users.length > 0 && (
        <Field label={t('recognitionPage.plateUser')}>
          <select className="input" value={userID} onChange={(e) => setUserID(e.target.value)}>
            <option value="">{t('recognitionPage.plateUserNone')}</option>
            {users.map((u) => (
              <option key={u.id} value={u.id}>{u.username}</option>
            ))}
          </select>
          <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
            {t('recognitionPage.faceUserHint')}
          </p>
        </Field>
      )}
      <Field label={t('recognitionPage.refPhoto')}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
          <input
            type="file"
            accept="image/*"
            id="face-photo"
            style={{ display: 'none' }}
            onChange={(e) => { const f = e.target.files?.[0]; if (f) pickPhoto(f) }}
          />
          <label htmlFor="face-photo" className="btn btn-outline btn-sm" style={{ cursor: 'pointer' }}>
            <Upload size={13} /> {t('recognitionPage.pickFile')}
          </label>
          <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
            {photo ? t('recognitionPage.photoChosen') : face?.photo_path ? t('recognitionPage.photoExists') : t('recognitionPage.photoNotChosen')}
          </span>
        </div>
        <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
          {t('recognitionPage.photoHint')}
        </p>
      </Field>
      <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer' }}>
        <input type="checkbox" checked={isBlocked} onChange={(e) => setIsBlocked(e.target.checked)} />
        {t('recognitionPage.blocked')}
      </label>

      <ModalActions onCancel={onClose} onSave={handleSave} saving={saving} />
    </ModalShell>
  )
}

// --- Номера ---

function PlatesTab() {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [showDisabled, setShowDisabled] = useState(false)
  const [editing, setEditing] = useState<KnownPlate | null>(null)
  const [creating, setCreating] = useState(false)
  const [merging, setMerging] = useState<KnownPlate | null>(null)

  const { data, loading, refetch } = useAsync<any>(
    () => platesAPI.list(showDisabled),
    [showDisabled],
  )

  const plates: KnownPlate[] = data?.plates || []

  const handleMerge = async (target: KnownPlate, ids: string[]): Promise<boolean> => {
    try {
      const res = await platesAPI.merge(target.id, ids)
      success(t('recognitionPage.plateMergeDone', {
        count: res.data.merged, events: res.data.matched,
      }))
      refetch()
      return true
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.plateMergeFailed'))
      return false
    }
  }

  const handleDelete = async (p: KnownPlate) => {
    if (!confirm(t('recognitionPage.confirmDeletePlate', { plate: p.plate }))) return
    try {
      await platesAPI.delete(p.id)
      success(t('recognitionPage.plateDeleted'))
      refetch()
    } catch {
      error(t('recognitionPage.deletePlateFailed'))
    }
  }

  const handleToggle = async (p: KnownPlate) => {
    try {
      await platesAPI.update(p.id, { enabled: !p.enabled })
      refetch()
    } catch {
      error(t('recognitionPage.updateFailed'))
    }
  }

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div className="card" style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 16 }}>
        <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer' }}>
          <input type="checkbox" checked={showDisabled} onChange={(e) => setShowDisabled(e.target.checked)} />
          {t('recognitionPage.showDisabled')}
        </label>
        <button className="btn btn-primary btn-sm" onClick={() => setCreating(true)}>
          <Car size={14} /> {t('recognitionPage.addPlate')}
        </button>
      </div>

      {plates.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <Car size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('recognitionPage.facesEmpty')}</p>
          <p style={{ fontSize: 13 }}>{t('recognitionPage.platesEmptyHint')}</p>
        </div>
      ) : (
        <div className="card" style={{ padding: 0 }}>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>{t('recognitionPage.thPlate')}</th>
                  <th>{t('recognitionPage.thOwner')}</th>
                  <th>{t('recognitionPage.thNote')}</th>
                  <th>{t('recognitionPage.thStatus')}</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {plates.map((p) => (
                  <tr key={p.id} style={{ opacity: p.enabled ? 1 : 0.55 }}>
                    <td>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                        <strong style={{ fontFamily: 'monospace', fontSize: 14 }}>{p.plate}</strong>
                        {p.is_blocked && <ShieldAlert size={14} style={{ color: 'var(--danger)' }} />}
                      </div>
                    </td>
                    <td style={{ fontSize: 13 }}>
                      {p.owner || '—'}
                      {/* Пользователь сервера: видно, чья это машина и что
                          по ней может сработать сценарий «приехал
                          пользователь». */}
                      {p.user_name && (
                        <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                          👤 {p.user_name}
                        </div>
                      )}
                    </td>
                    <td style={{ fontSize: 13, color: 'var(--text-secondary)' }}>{p.note || '—'}</td>
                    <td>
                      {p.is_blocked ? (
                        <span style={{ fontSize: 11, color: 'var(--danger)' }}>{t('recognitionPage.statusBlocked')}</span>
                      ) : (
                        <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                          {p.enabled ? t('recognitionPage.statusActive') : t('recognitionPage.statusDisabled')}
                        </span>
                      )}
                    </td>
                    <td>
                      <div style={{ display: 'flex', gap: 6 }}>
                        <button className="btn btn-outline btn-sm btn-icon" title={t('recognitionPage.editHint')} onClick={() => setEditing(p)}>
                          <Pencil size={13} />
                        </button>
                        <button className="btn btn-outline btn-sm btn-icon" title={t('recognitionPage.plateMergeHint')} onClick={() => setMerging(p)}>
                          <Merge size={13} />
                        </button>
                        <button className="btn btn-outline btn-sm btn-icon" title={p.enabled ? t('recognitionPage.disableHint') : t('recognitionPage.enableHint')} onClick={() => handleToggle(p)}>
                          {p.enabled ? <ToggleRight size={13} /> : <ToggleLeft size={13} />}
                        </button>
                        <button
                          className="btn btn-outline btn-sm btn-icon"
                          style={{ color: 'var(--danger)', borderColor: 'var(--danger)' }}
                          title={t('recognitionPage.deleteHint')}
                          onClick={() => handleDelete(p)}
                        >
                          <Trash2 size={13} />
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {creating && (
        <PlateModal onClose={() => setCreating(false)} onSaved={() => { setCreating(false); refetch() }} />
      )}
      {editing && (
        <PlateModal plate={editing} onClose={() => setEditing(null)} onSaved={() => { setEditing(null); refetch() }} />
      )}
      {merging && (
        <MergePlateModal
          plate={merging}
          plates={plates}
          onClose={() => setMerging(null)}
          onMerge={(ids) => handleMerge(merging, ids)}
        />
      )}
    </div>
  )
}

/**
 * Голоса: эталоны голосов, привязанные к учётной записи.
 *
 * Живут рядом с лицами и номерами, потому что смысл у них тот же: по
 * привязке к пользователю сценарий понимает «пришла Катя» не перечисляя
 * её голос в условиях, а дверь по голосу требует лицо этого же человека
 * в кадре (require_face_sec). Вектор эталона считается по звуку — из уже
 * случившейся фразы или из загруженного файла.
 */
function VoicesTab() {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [editing, setEditing] = useState<VoicePrint | null>(null)
  const [creating, setCreating] = useState(false)

  // all=true: выключенные эталоны остаются в таблице, иначе их нечем
  // снова включить — переключатель в строке работает только с видимой записью.
  const { data, loading, refetch } = useAsync<any>(() => voicesAPI.list({ all: true }), [])

  const voices: VoicePrint[] = data?.voices || []

  const handleDelete = async (v: VoicePrint) => {
    if (!confirm(t('recognitionPage.confirmDeleteVoice', { name: v.name }))) return
    try {
      await voicesAPI.remove(v.id)
      success(t('recognitionPage.voiceDeleted'))
      refetch()
    } catch {
      error(t('recognitionPage.deleteRecordFailed'))
    }
  }

  const handleToggle = async (v: VoicePrint) => {
    try {
      // enabled уходит только здесь: сохранение формы эталона не должно
      // молча менять активность, которую оператор выставил в строке.
      await voicesAPI.update(v.id, {
        name: v.name,
        user_id: v.user_id || null,
        face_id: v.face_id ?? null,
        enabled: !v.enabled,
      })
      refetch()
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.updateFailed'))
    }
  }

  if (loading) return <div className="spinner" />

  return (
    <div>
      <div className="card" style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 16 }}>
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.voicesHint')}
        </div>
        <button className="btn btn-primary btn-sm" onClick={() => setCreating(true)}>
          <Mic size={14} /> {t('recognitionPage.addVoice')}
        </button>
      </div>

      {voices.length === 0 ? (
        <div className="card" style={{ textAlign: 'center', padding: 60, color: 'var(--text-secondary)' }}>
          <Mic size={48} style={{ marginBottom: 16, opacity: 0.3 }} />
          <p>{t('recognitionPage.voicesEmpty')}</p>
          <p style={{ fontSize: 13 }}>{t('recognitionPage.voicesEmptyHint')}</p>
        </div>
      ) : (
        <div className="card" style={{ padding: 0 }}>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>{t('recognitionPage.thVoice')}</th>
                  <th>{t('recognitionPage.plateUser')}</th>
                  <th>{t('recognitionPage.voiceModel')}</th>
                  <th>{t('recognitionPage.thStatus')}</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {voices.map((v) => (
                  <tr key={v.id} style={{ opacity: v.enabled ? 1 : 0.55 }}>
                    <td style={{ fontSize: 13 }}>
                      <strong>{v.name}</strong>
                      {v.created_at && (
                        <div style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                          {formatDateTime(v.created_at)}
                        </div>
                      )}
                    </td>
                    <td style={{ fontSize: 13 }}>
                      {/* Человек эталона: сначала лицо (единый контур
                          «лицо + голос»), затем учётная запись и только
                          потом имя самого эталона — оно остаётся, даже
                          когда привязок нет. */}
                      <span>👤 {v.face_name || v.user_name || v.name}</span>
                    </td>
                    <td style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                      {v.model || '—'}
                    </td>
                    <td>
                      <span style={{ fontSize: 11, color: 'var(--text-secondary)' }}>
                        {v.enabled ? t('recognitionPage.statusActive') : t('recognitionPage.statusDisabled')}
                      </span>
                    </td>
                    <td>
                      <div style={{ display: 'flex', gap: 6 }}>
                        <button
                          className="btn btn-outline btn-sm btn-icon"
                          title={t('recognitionPage.voiceBindHint')}
                          onClick={() => setEditing(v)}
                        >
                          <Pencil size={13} />
                        </button>
                        <button
                          className="btn btn-outline btn-sm btn-icon"
                          title={v.enabled ? t('recognitionPage.disableHint') : t('recognitionPage.enableHint')}
                          onClick={() => void handleToggle(v)}
                        >
                          {v.enabled ? <ToggleRight size={13} /> : <ToggleLeft size={13} />}
                        </button>
                        <button
                          className="btn btn-outline btn-sm btn-icon"
                          style={{ color: 'var(--danger)', borderColor: 'var(--danger)' }}
                          title={t('recognitionPage.deleteHint')}
                          onClick={() => handleDelete(v)}
                        >
                          <Trash2 size={13} />
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {creating && (
        <VoiceModal onClose={() => setCreating(false)} onSaved={() => { setCreating(false); refetch() }} />
      )}
      {editing && (
        <VoiceModal voice={editing} onClose={() => setEditing(null)} onSaved={() => { setEditing(null); refetch() }} />
      )}
    </div>
  )
}

/**
 * Эталон голоса: имя, владелец, человек по лицу и файл записи.
 *
 * Привязка к пользователю — главное поле: без неё голос знает только
 * «кто-то знакомый сказал», а с ней сценарий видит «сказала Катя». Лицо —
 * второй якорь того же человека: единый контур держит голос и лицо на
 * одной карточке, а не в двух независимых справочниках.
 */
function VoiceModal({ voice, onClose, onSaved }: {
  voice?: VoicePrint
  onClose: () => void
  onSaved: () => void
}) {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [name, setName] = useState(voice?.name || '')
  const [userID, setUserID] = useState(voice?.user_id || '')
  const [faceID, setFaceID] = useState(voice?.face_id || '')
  const [file, setFile] = useState<File | null>(null)
  const [saving, setSaving] = useState(false)
  // Список пользователей требует права users.manage: без него он пуст и
  // выбор не показывается — привязку тогда делает тот, у кого право есть.
  const [users, setUsers] = useState<{ id: string; username: string }[]>([])
  // Люди справочника лиц: выбор подставляет имя человека и его привязку,
  // чтобы голос не заводился третьим именем того же человека.
  const [faces, setFaces] = useState<{ id: string; name: string; user_id?: string | null }[]>([])

  useEffect(() => {
    usersAPI.list()
      .then((res) => setUsers((res.data ?? []).map((u) => ({ id: u.id, username: u.username }))))
      .catch(() => setUsers([]))
    facesAPI.list(true)
      .then((res) => setFaces((res.data.faces ?? []).map((f) => ({ id: f.id, name: f.name, user_id: f.user_id }))))
      .catch(() => setFaces([]))
  }, [])

  const pickFace = (id: string) => {
    setFaceID(id)
    const face = faces.find((f) => f.id === id)
    if (face) {
      setName(face.name)
      // У лица может быть своя учётная запись: голос за того же человека
      // логично привязать к ней же, не заставляя выбирать дважды.
      if (face.user_id) setUserID(face.user_id)
    }
  }

  const handleSave = async () => {
    if (!name.trim()) {
      error(t('recognitionPage.nameRequired'))
      return
    }
    if (!voice && !file) {
      error(t('recognitionPage.voiceFileRequired'))
      return
    }
    setSaving(true)
    try {
      if (file) {
        // С файлом — новый эталон с теми же именем и привязками: это
        // добавление сэмпла к человеку, а не правка существующей записи.
        // Текущий эталон при этом не трогаем.
        await voicesAPI.fromAudio({
          file,
          name: name.trim(),
          ...(userID ? { user_id: userID } : {}),
          ...(faceID ? { face_id: faceID } : {}),
        })
        success(voice ? t('recognitionPage.voiceSampleAdded') : t('recognitionPage.voiceAdded'))
      } else if (voice) {
        await voicesAPI.update(voice.id, {
          name: name.trim(),
          user_id: userID || null,
          face_id: faceID || null,
        })
        success(t('recognitionPage.recordUpdated'))
      }
      onSaved()
    } catch (e: any) {
      // Причина отказа детектора (коротко/тихо/клиппинг) человекочитаема
      // и приходит в error — показываем её как есть, а не общий текст.
      error(e?.response?.data?.error || t('recognitionPage.saveRecordFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <ModalShell title={voice ? t('recognitionPage.editVoiceTitle') : t('recognitionPage.newVoiceTitle')} onClose={onClose}>
      <Field label={t('recognitionPage.name')}>
        <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder={t('recognitionPage.voiceNamePlaceholder')} autoFocus />
      </Field>
      {faces.length > 0 && (
        <Field label={t('recognitionPage.voiceFace')}>
          <select className="input" value={faceID} onChange={(e) => pickFace(e.target.value)}>
            <option value="">{t('recognitionPage.voiceFaceNone')}</option>
            {faces.map((f) => (
              <option key={f.id} value={f.id}>{f.name}</option>
            ))}
          </select>
          <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
            {t('recognitionPage.voiceFaceHint')}
          </p>
        </Field>
      )}
      <Field label={voice ? t('recognitionPage.addVoiceSample') : t('recognitionPage.voiceFile')}>
        <input
          type="file"
          accept="audio/*"
          className="input"
          onChange={(e) => setFile(e.target.files?.[0] || null)}
        />
        <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
          {t('recognitionPage.voiceFileHint')}
          {voice ? ` ${t('recognitionPage.voiceAddSampleHint')}` : ''}
        </p>
      </Field>
      {users.length > 0 && (
        <Field label={t('recognitionPage.plateUser')}>
          <select className="input" value={userID} onChange={(e) => setUserID(e.target.value)}>
            <option value="">{t('recognitionPage.plateUserNone')}</option>
            {users.map((u) => (
              <option key={u.id} value={u.id}>{u.username}</option>
            ))}
          </select>
          <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
            {t('recognitionPage.voiceUserHint')}
          </p>
        </Field>
      )}
      <ModalActions onCancel={onClose} onSave={() => void handleSave()} saving={saving} />
    </ModalShell>
  )
}

/**
 * Объединение дублей номеров.
 *
 * Два одинаковых автомобиля в справочнике появляются из разного написания:
 * латиница вместо кириллицы, пробел внутри, нуль вместо буквы «O».
 * Сравнение идёт по нормализованному номеру (`plate_norm`), поэтому записи с
 * одинаковой нормой показываются первыми — обычно это и есть дубли. Совпадение
 * владельца — второй признак: один человек с двумя машинами тоже бывает, но
 * такой случай реже, и его видно по номеру. Обычная причина дубля — кириллица
 * вместо латиницы: нормализатор такие номера не склеивает, и без второго
 * признака они разъехались бы по алфавиту.
 */
function MergePlateModal({ plate, plates, onClose, onMerge }: {
  plate: KnownPlate
  plates: KnownPlate[]
  onClose: () => void
  onMerge: (ids: string[]) => Promise<boolean>
}) {
  const { t } = useTranslation()
  const [selected, setSelected] = useState<string[]>([])
  const [busy, setBusy] = useState(false)

  const ownerKey = plate.owner.trim().toLowerCase()
  const rank = (p: KnownPlate) => {
    if (p.plate_norm === plate.plate_norm) return 0
    if (ownerKey && p.owner.trim().toLowerCase() === ownerKey) return 1
    return 2
  }

  const others = plates
    .filter((p) => p.id !== plate.id)
    .slice()
    .sort((a, b) => {
      const byRank = rank(a) - rank(b)
      if (byRank !== 0) return byRank
      return a.plate.localeCompare(b.plate)
    })
  const twins = others.filter((p) => p.plate_norm === plate.plate_norm).length
  const sameOwner = others.filter((p) => rank(p) === 1).length

  const toggle = (id: string) => setSelected((prev) => (
    prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]
  ))

  const run = async () => {
    if (selected.length === 0) return
    setBusy(true)
    const ok = await onMerge(selected)
    setBusy(false)
    if (ok) onClose()
  }

  return (
    <ModalShell title={t('recognitionPage.plateMergeTitle', { plate: plate.plate })} onClose={onClose} wide>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: 0 }}>
        {t('recognitionPage.plateMergeIntro')}
      </p>
      {twins > 0 && (
        <p style={{ fontSize: 12, color: 'var(--warning, #f59e0b)', margin: 0 }}>
          {t('recognitionPage.plateMergeTwins', { count: twins })}
        </p>
      )}
      {twins === 0 && sameOwner > 0 && (
        <p style={{ fontSize: 12, color: 'var(--warning, #f59e0b)', margin: 0 }}>
          {t('recognitionPage.plateMergeOwner', { count: sameOwner })}
        </p>
      )}

      {others.length === 0 ? (
        <div style={{ fontSize: 13, color: 'var(--text-secondary)' }}>
          {t('recognitionPage.plateMergeEmpty')}
        </div>
      ) : (
        <div style={{ display: 'grid', gap: 6, maxHeight: '50vh', overflowY: 'auto' }}>
          {others.map((p) => {
            const checked = selected.includes(p.id)
            return (
              <label
                key={p.id}
                style={{
                  display: 'flex', alignItems: 'center', gap: 10, cursor: 'pointer',
                  border: `1px solid ${checked ? 'var(--accent)' : 'var(--border)'}`,
                  borderRadius: 8, padding: 8,
                  opacity: p.enabled ? 1 : 0.6,
                }}
              >
                <input type="checkbox" checked={checked} onChange={() => toggle(p.id)} />
                <span style={{ minWidth: 0, flex: 1 }}>
                  <span style={{ display: 'block', fontSize: 13, fontWeight: 600, fontFamily: 'monospace' }}>
                    {p.plate}
                  </span>
                  <span style={{
                    display: 'block', fontSize: 11, color: 'var(--text-secondary)',
                    overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                  }}>
                    {p.owner || '—'}
                    {p.note ? ` · ${p.note}` : ''}
                  </span>
                </span>
              </label>
            )
          })}
        </div>
      )}

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
        <button className="btn btn-outline btn-sm" onClick={onClose}>
          {t('common.cancel')}
        </button>
        <button
          className="btn btn-primary btn-sm"
          disabled={busy || selected.length === 0}
          onClick={() => void run()}
        >
          <Merge size={13} /> {t('recognitionPage.plateMergeAction', { count: selected.length })}
        </button>
      </div>
    </ModalShell>
  )
}

function PlateModal({ plate, onClose, onSaved }: {
  plate?: KnownPlate
  onClose: () => void
  onSaved: () => void
}) {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [value, setValue] = useState(plate?.plate || '')
  const [owner, setOwner] = useState(plate?.owner || '')
  const [note, setNote] = useState(plate?.note || '')
  const [isBlocked, setIsBlocked] = useState(plate?.is_blocked || false)
  const [saving, setSaving] = useState(false)
  // Привязка машины к учётной записи сервера. Список пользователей требует
  // права users.manage: без него он пуст, и выбор просто не показывается,
  // а уже сохранённая привязка остаётся нетронутой (то же значение уходит
  // обратно при сохранении).
  const [users, setUsers] = useState<{ id: string; username: string }[]>([])
  const [userID, setUserID] = useState(plate?.user_id || '')

  useEffect(() => {
    usersAPI.list()
      .then((res) => setUsers((res.data ?? []).map((u) => ({ id: u.id, username: u.username }))))
      .catch(() => setUsers([]))
  }, [])

  const handleSave = async () => {
    if (!value.trim()) {
      error(t('recognitionPage.plateRequired'))
      return
    }
    setSaving(true)
    try {
      if (plate) {
        await platesAPI.update(plate.id, {
          plate: value.trim(), owner, note, is_blocked: isBlocked, user_id: userID,
        })
        success(t('recognitionPage.plateUpdated'))
      } else {
        await platesAPI.create({
          plate: value.trim(), owner, note, is_blocked: isBlocked, user_id: userID,
        })
        success(t('recognitionPage.plateAdded'))
      }
      onSaved()
    } catch {
      // Бэкенд отвергает дубликаты — текст ошибки показываем как есть
      error(t('recognitionPage.plateSaveFailed'))
    } finally {
      setSaving(false)
    }
  }

  return (
    <ModalShell title={plate ? t('recognitionPage.editPlateTitle') : t('recognitionPage.newPlateTitle')} onClose={onClose}>
      <Field label={t('recognitionPage.plateNumber')}>
        <input
          className="input"
          value={value}
          onChange={(e) => setValue(e.target.value)}
          placeholder={t('recognitionPage.platePlaceholder')}
          style={{ fontFamily: 'monospace' }}
          autoFocus
        />
        <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
          {t('recognitionPage.plateCompareHint')}
        </p>
      </Field>
      <Field label={t('recognitionPage.owner')}>
        <input className="input" value={owner} onChange={(e) => setOwner(e.target.value)} placeholder={t('recognitionPage.ownerPlaceholder')} />
      </Field>
      {users.length > 0 && (
        <Field label={t('recognitionPage.plateUser')}>
          <select className="input" value={userID} onChange={(e) => setUserID(e.target.value)}>
            <option value="">{t('recognitionPage.plateUserNone')}</option>
            {users.map((u) => (
              <option key={u.id} value={u.id}>{u.username}</option>
            ))}
          </select>
          <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 6 }}>
            {t('recognitionPage.plateUserHint')}
          </p>
        </Field>
      )}
      <Field label={t('recognitionPage.note')}>
        <input className="input" value={note} onChange={(e) => setNote(e.target.value)} placeholder={t('recognitionPage.plateNotePlaceholder')} />
      </Field>
      <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer' }}>
        <input type="checkbox" checked={isBlocked} onChange={(e) => setIsBlocked(e.target.checked)} />
        {t('recognitionPage.blocked')}
      </label>

      <ModalActions onCancel={onClose} onSave={handleSave} saving={saving} />
    </ModalShell>
  )
}

// --- Настройки распознавания ---

function RecognitionSettingsPanel() {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const [cameraModal, setCameraModal] = useState(false)

  const { data, loading, refetch } = useAsync<any>(() => recognitionAPI.getSettings(), [])

  const settings: RecognitionSettings | undefined = data

  const update = async (patch: Partial<RecognitionSettings>) => {
    try {
      await recognitionAPI.updateSettings(patch)
      success(t('recognitionPage.settingsSaved'))
      refetch()
    } catch {
      error(t('recognitionPage.settingsSaveFailed'))
    }
  }

  if (loading) return null

  return (
    <div className="card" style={{ marginTop: 20 }}>
      <div
        style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', cursor: 'pointer' }}
        onClick={() => setOpen(!open)}
      >
        <div>
          <strong style={{ fontSize: 14 }}>{t('recognitionPage.settingsTitle')}</strong>
          <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '2px 0 0' }}>
            {t('recognitionPage.settingsHint')}
          </p>
        </div>
        <span style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
          {open ? t('recognitionPage.collapse') : t('recognitionPage.expand')}
        </span>
      </div>

      {open && settings && (
        <div style={{ marginTop: 16, display: 'grid', gap: 20 }}>
          <section>
            <h4 style={{ fontSize: 13, marginBottom: 10 }}>{t('recognitionPage.facesSection')}</h4>
            <Toggle
              label={t('recognitionPage.facesEnabled')}
              checked={settings.faces.enabled}
              onChange={(v) => update({ faces: { ...settings.faces, enabled: v } })}
            />
            <Slider
              label={t('recognitionPage.similarityThreshold')}
              value={settings.faces.threshold}
              min={0.2}
              max={0.8}
              step={0.01}
              hint={t('recognitionPage.similarityHint')}
              onChange={(v) => update({ faces: { ...settings.faces, threshold: v } })}
            />
            <Toggle
              label={t('recognitionPage.alertBlockedFaces')}
              checked={settings.faces.alert_blocked}
              onChange={(v) => update({ faces: { ...settings.faces, alert_blocked: v } })}
            />
          </section>

          <section>
            <h4 style={{ fontSize: 13, marginBottom: 10 }}>{t('recognitionPage.platesSection')}</h4>
            <Toggle
              label={t('recognitionPage.platesEnabled')}
              checked={settings.plates.enabled}
              onChange={(v) => update({ plates: { ...settings.plates, enabled: v } })}
            />
            <Slider
              label={t('recognitionPage.ocrThreshold')}
              value={settings.plates.threshold}
              min={0.3}
              max={0.95}
              step={0.01}
              hint={t('recognitionPage.ocrHint')}
              onChange={(v) => update({ plates: { ...settings.plates, threshold: v } })}
            />
            <Toggle
              label={t('recognitionPage.alertBlockedPlates')}
              checked={settings.plates.alert_blocked}
              onChange={(v) => update({ plates: { ...settings.plates, alert_blocked: v } })}
            />
            {/* Атрибуты машины приходят от движка атрибутики вместе с
                номером. Приём выключен — их не будет ни в журнале, ни в
                поиске: обещание «не принимаем» не должно оставаться
                словами. */}
            <Toggle
              label={t('recognitionPage.vehicleAttrs')}
              checked={settings.plates.vehicle_attributes}
              onChange={(v) => update({ plates: { ...settings.plates, vehicle_attributes: v } })}
            />
            {settings.plates.vehicle_attributes && (
              <Slider
                label={t('recognitionPage.vehicleThreshold')}
                value={settings.plates.vehicle_min_confidence}
                min={0}
                max={0.9}
                step={0.05}
                hint={t('recognitionPage.vehicleHint')}
                onChange={(v) => update({ plates: { ...settings.plates, vehicle_min_confidence: v } })}
              />
            )}
          </section>

          <section>
            <h4 style={{ fontSize: 13, marginBottom: 10 }}>{t('recognitionPage.voicesSection')}</h4>
            {/* Порог 0.6 по умолчанию — замер на детекторе (свои пары
                0.64–0.83, чужие 0.11–0.56); запас ниже 0.2 не нужен,
                потому что короткие фразы всё равно дают слабый вектор. */}
            <Toggle
              label={t('recognitionPage.voicesEnabled')}
              checked={(settings.voices ?? { enabled: false, threshold: 0.6 }).enabled}
              onChange={(v) => update({
                voices: { ...(settings.voices ?? { enabled: false, threshold: 0.6 }), enabled: v },
              })}
            />
            <Slider
              label={t('recognitionPage.voiceThreshold')}
              value={(settings.voices ?? { enabled: false, threshold: 0.6 }).threshold}
              min={0.2}
              max={0.9}
              step={0.01}
              hint={t('recognitionPage.voiceThresholdHint')}
              onChange={(v) => update({
                voices: { ...(settings.voices ?? { enabled: false, threshold: 0.6 }), threshold: v },
              })}
            />
          </section>

          <section>
            <h4 style={{ fontSize: 13, marginBottom: 10 }}>{t('recognitionPage.cameraThresholdsSection')}</h4>
            <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 10px' }}>
              {t('recognitionPage.cameraThresholdsHint')}
            </p>
            <button className="btn btn-outline btn-sm" onClick={() => setCameraModal(true)}>
              {t('recognitionPage.cameraThresholdsOpen')}
            </button>
          </section>

          <section>
            <FacesReembedSection />
          </section>
        </div>
      )}

      {cameraModal && settings && (
        <CameraThresholdsModal
          globalFace={settings.faces.threshold}
          onClose={() => setCameraModal(false)}
        />
      )}
    </div>
  )
}

/**
 * Пороги по камерам.
 *
 * Пустое поле значит «как в общих настройках»: порог 0 — тоже осмысленное
 * значение («показывать всё»), и путать его с «не задано» нельзя.
 * Сохранение идёт построчно: оператор меняет одну камеру и не ждёт,
 * пока до сохранится весь список.
 */
function CameraThresholdsModal({ globalFace, onClose }: {
  globalFace: number
  onClose: () => void
}) {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [saving, setSaving] = useState<string | null>(null)

  const cameras = useAsync<Camera[]>(() => camerasAPI.list(), [])
  const overrides = useAsync<{ thresholds: CameraThreshold[] }>(
    () => recognitionAPI.cameraThresholds(), [],
  )

  const [draft, setDraft] = useState<Record<string, { face: string; search: string }>>({})

  // Черновик собирается из ответа один раз: иначе каждое обновление списка
  // затирало бы то, что оператор уже ввёл.
  useEffect(() => {
    const saved = overrides.data?.thresholds || []
    const next: Record<string, { face: string; search: string }> = {}
    for (const item of saved) {
      next[item.camera_id] = {
        face: item.face_cluster == null ? '' : String(item.face_cluster),
        search: item.search == null ? '' : String(item.search),
      }
    }
    setDraft(next)
  }, [overrides.data])

  const parse = (raw: string): number | null => {
    const trimmed = raw.trim().replace(',', '.')
    if (trimmed === '') return null
    const value = Number(trimmed)
    if (!Number.isFinite(value) || value < 0 || value > 1) return NaN
    return value
  }

  const save = async (camera: Camera) => {
    const row = draft[camera.id] || { face: '', search: '' }
    const face = parse(row.face)
    const search = parse(row.search)
    if (Number.isNaN(face) || Number.isNaN(search)) {
      error(t('recognitionPage.cameraThresholdsRange'))
      return
    }
    setSaving(camera.id)
    try {
      await recognitionAPI.setCameraThresholds(camera.id, { face_cluster: face, search })
      success(t('recognitionPage.cameraThresholdsSaved', { camera: camera.name }))
      overrides.refetch()
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.settingsSaveFailed'))
    } finally {
      setSaving(null)
    }
  }

  const list = cameras.data || []

  return (
    <ModalShell title={t('recognitionPage.cameraThresholdsTitle')} onClose={onClose} wide>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: 0 }}>
        {t('recognitionPage.cameraThresholdsIntro')}
      </p>

      {cameras.loading ? (
        <div className="spinner" />
      ) : (
        <div className="table-wrap" style={{ maxHeight: '50vh', overflowY: 'auto' }}>
          <table>
            <thead>
              <tr>
                <th>{t('recognitionPage.thCamera')}</th>
                <th>{t('recognitionPage.cameraThresholdsFace')}</th>
                <th>{t('recognitionPage.cameraThresholdsSearch')}</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {list.map((camera) => {
                const row = draft[camera.id] || { face: '', search: '' }
                return (
                  <tr key={camera.id}>
                    <td style={{ fontSize: 13 }}>{camera.name}</td>
                    <td>
                      <input
                        className="input"
                        style={{ width: 90 }}
                        inputMode="decimal"
                        value={row.face}
                        placeholder={globalFace.toFixed(2)}
                        onChange={(e) => setDraft({
                          ...draft,
                          [camera.id]: { ...row, face: e.target.value },
                        })}
                      />
                    </td>
                    <td>
                      <input
                        className="input"
                        style={{ width: 90 }}
                        inputMode="decimal"
                        value={row.search}
                        onChange={(e) => setDraft({
                          ...draft,
                          [camera.id]: { ...row, search: e.target.value },
                        })}
                      />
                    </td>
                    <td>
                      <button
                        className="btn btn-outline btn-sm"
                        disabled={saving === camera.id}
                        onClick={() => void save(camera)}
                      >
                        {saving === camera.id ? t('common.saving') : t('common.save')}
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}

      <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
        <button className="btn btn-outline btn-sm" onClick={onClose}>{t('common.close')}</button>
      </div>
    </ModalShell>
  )
}

/**
 * Пересчёт векторов лиц при смене модели.
 *
 * Вектор — это координаты в пространстве конкретной модели. После смены
 * набора insightface старые векторы остаются в базе, и сравнение «новый
 * эталон против старого события» даёт случайные числа: распознавание не
 * падает, а молча перестаёт работать. Поэтому пересчитывать нужно всё, и по
 * кнопке, а не по одному лицу через карточку.
 *
 * Идёт порциями: каждое лицо — это чтение снимка и прогон ArcFace, и сотни
 * лиц в одном запросе оборвали бы соединение. Остаток после каждой порции
 * показывает сервер — он же и считает его в базе.
 */
function FacesReembedSection() {
  const { success, error } = useToast()
  const { t } = useTranslation()
  const [model, setModel] = useState('buffalo_l')
  const [running, setRunning] = useState(false)
  const [progress, setProgress] = useState<{ done: number; failed: number } | null>(null)

  const status = useAsync<{ total: number; events: number; known_faces: number; failed: number }>(
    () => recognitionAPI.facesReembedStatus(model), [model],
  )

  const run = async () => {
    setRunning(true)
    setProgress({ done: 0, failed: 0 })
    let done = 0
    let failed = 0
    try {
      // Предел на число порций — страховка от бесконечного цикла, если
      // сервер не сможет пересчитать снимки и остаток перестанет убывать.
      for (let step = 0; step < 400; step++) {
        const res = await recognitionAPI.reembedFaces(model, 30)
        done += res.data.processed
        failed += res.data.failed
        setProgress({ done, failed })
        if (res.data.remaining + res.data.known_remaining === 0) break
        // Ничего не пересчитали, а остаток есть — значит дальше будет то же
        // самое. Выходим, вместо того чтобы крутиться вхолостую.
        if (res.data.processed === 0) break
      }
      success(t('recognitionPage.reembedDone', { count: done, failed }))
      status.refetch()
    } catch (e: any) {
      error(e?.response?.data?.error || t('recognitionPage.reembedFailed'))
    } finally {
      setRunning(false)
    }
  }

  const total = status.data?.total ?? 0

  return (
    <div>
      <h4 style={{ fontSize: 13, marginBottom: 10 }}>{t('recognitionPage.reembedSection')}</h4>
      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '0 0 10px' }}>
        {t('recognitionPage.reembedHint')}
      </p>

      <div style={{ display: 'flex', alignItems: 'flex-end', gap: 10, flexWrap: 'wrap' }}>
        <Field label={t('recognitionPage.reembedModel')}>
          <input
            className="input"
            style={{ width: 180 }}
            value={model}
            onChange={(e) => setModel(e.target.value.trim())}
            placeholder="buffalo_l"
          />
        </Field>
        <button className="btn btn-outline btn-sm" onClick={() => status.refetch()} disabled={running || !model}>
          {t('recognitionPage.reembedCheck')}
        </button>
        <button className="btn btn-primary btn-sm" onClick={() => void run()} disabled={running || !model || total === 0}>
          {running ? t('recognitionPage.reembedRunning') : t('recognitionPage.reembedStart')}
        </button>
      </div>

      <p style={{ fontSize: 12, color: 'var(--text-secondary)', margin: '10px 0 0' }}>
        {status.loading
          ? t('common.loading')
          : total === 0
            ? t('recognitionPage.reembedNothing')
            : t('recognitionPage.reembedPending', {
                total, events: status.data?.events ?? 0, faces: status.data?.known_faces ?? 0,
              })}
      </p>

      {(status.data?.failed ?? 0) > 0 && (
        <p style={{ fontSize: 12, color: 'var(--warning, #f59e0b)', margin: '6px 0 0' }}>
          {t('recognitionPage.reembedFailedEarlier', { count: status.data?.failed ?? 0 })}
        </p>
      )}

      {progress && (
        <p style={{ fontSize: 12, margin: '6px 0 0' }}>
          {t('recognitionPage.reembedProgress', { done: progress.done, failed: progress.failed })}
        </p>
      )}
    </div>
  )
}

// --- Общие элементы интерфейса ---

function ModalShell({ title, onClose, children, wide }: {
  title: string
  onClose: () => void
  children: React.ReactNode
  /** Широкое окно — для галереи кадров, а не для формы ввода. */
  wide?: boolean
}) {
  return (
    <div
      onClick={onClose}
      style={{
        position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.6)',
        display: 'flex', alignItems: 'center', justifyContent: 'center', zIndex: 1000, padding: 20,
      }}
    >
      <div
        onClick={(e) => e.stopPropagation()}
        className="card"
        style={{
          maxWidth: wide ? 900 : 460, width: '100%', display: 'grid', gap: 14,
          // Окно может быть выше экрана (галерея кадров) — прокручиваем
          // содержимое, а не вылезаем за пределы страницы.
          maxHeight: '90vh', overflowY: 'auto',
        }}
      >
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
          <h3 style={{ margin: 0, fontSize: 15 }}>{title}</h3>
          <button className="btn btn-outline btn-sm" onClick={onClose}>
            <X size={14} />
          </button>
        </div>
        {children}
      </div>
    </div>
  )
}

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div>
      <label style={{ display: 'block', fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
        {label}
      </label>
      {children}
    </div>
  )
}

function ModalActions({ onCancel, onSave, saving }: {
  onCancel: () => void
  onSave: () => void
  saving: boolean
}) {
  const { t } = useTranslation()
  return (
    <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8, marginTop: 4 }}>
      <button className="btn btn-outline btn-sm" onClick={onCancel}>{t('common.cancel')}</button>
      <button className="btn btn-primary btn-sm" onClick={onSave} disabled={saving}>
        {saving ? t('common.saving') : t('common.save')}
      </button>
    </div>
  )
}

function Toggle({ label, checked, onChange }: {
  label: string
  checked: boolean
  onChange: (v: boolean) => void
}) {
  return (
    <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, cursor: 'pointer', marginBottom: 10 }}>
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      {label}
    </label>
  )
}

function Slider({ label, value, min, max, step, hint, onChange }: {
  label: string
  value: number
  min: number
  max: number
  step: number
  hint?: string
  onChange: (v: number) => void
}) {
  return (
    <div style={{ marginBottom: 10 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 12, marginBottom: 6 }}>
        <span style={{ color: 'var(--text-secondary)' }}>{label}</span>
        <span style={{ fontFamily: 'monospace' }}>{value.toFixed(2)}</span>
      </div>
      <input
        type="range"
        min={min}
        max={max}
        step={step}
        value={value}
        style={{ width: '100%' }}
        // Отправляем значение по отпусканию ползунка, чтобы не спамить API
        onChange={(e) => onChange(parseFloat(e.target.value))}
      />
      {hint && (
        <p style={{ fontSize: 11, color: 'var(--text-secondary)', marginTop: 4 }}>{hint}</p>
      )}
    </div>
  )
}
