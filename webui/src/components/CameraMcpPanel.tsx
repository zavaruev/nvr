import { useCallback, useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Brain, Loader2, Power, RefreshCw } from 'lucide-react'
import { camerasAPI, type CameraMcpState } from '../api/client'
import { useToast } from '../context/ToastContext'

/**
 * MCP-доступ к камере OpenIPC: встроенный в прошивку MCP-сервер.
 *
 * Отдельная панель в карточке камеры, а не галочка в настройках: включение
 * здесь означает не «настройку изображения», а открытие доступа — ассистент
 * получает возможность смотреть камерой (и, при наличии головы, поворачивать
 * её). Поэтому панель показывает состояние и что именно камера умеет, а не
 * только переключатель.
 *
 * Токен камеры наружу не отдаётся: его хранит сервер, а внешний ассистент
 * получает инструменты камеры через наш MCP-сервер (/mcp) со своими правами.
 */
export default function CameraMcpPanel({ cameraId }: { cameraId: string }) {
  const { t } = useTranslation()
  const toast = useToast()
  const [state, setState] = useState<CameraMcpState | null>(null)
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    try {
      const res = await camerasAPI.getCameraMcp(cameraId)
      setState(res.data)
      setError('')
    } catch (e: any) {
      setError(e?.response?.data?.error || t('cameraMcpPanel.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [cameraId, t])

  useEffect(() => {
    setLoading(true)
    void load()
  }, [load])

  const enable = async () => {
    setBusy(true)
    setError('')
    try {
      const res = await camerasAPI.enableCameraMcp(cameraId)
      setState(res.data)
      // Сервер вернул новое состояние: если на камере всё же не получилось
      // (например, прошивка без mcp), объяснение уже в state.error.
      if (res.data?.error) {
        toast.error(res.data.error)
      } else {
        toast.success(t('cameraMcpPanel.enabledToast'))
      }
    } catch (e: any) {
      const message = e?.response?.data?.error || t('cameraMcpPanel.enableFailed')
      setError(message)
      toast.error(message)
    } finally {
      setBusy(false)
    }
  }

  const disable = async () => {
    setBusy(true)
    setError('')
    try {
      const res = await camerasAPI.disableCameraMcp(cameraId)
      setState(res.data)
      toast.success(t('cameraMcpPanel.disabledToast'))
    } catch (e: any) {
      const message = e?.response?.data?.error || t('cameraMcpPanel.disableFailed')
      setError(message)
      toast.error(message)
    } finally {
      setBusy(false)
    }
  }

  if (loading) {
    return (
      <div className="card" style={{ padding: 20, display: 'flex', gap: 8, alignItems: 'center' }}>
        <Loader2 size={16} className="spin" />
        {t('cameraMcpPanel.loading')}
      </div>
    )
  }

  if (!state) {
    return (
      <div className="card" style={{ padding: 20, color: 'var(--danger, #d33)' }}>
        {error || t('cameraMcpPanel.loadFailed')}
      </div>
    )
  }

  // Старый образ: MCP в прошивке ещё нет. Это не поломка, а «не поддерживается»,
  // и оператору важен следующий шаг — обновить прошивку, а не искать ошибку.
  if (!state.supported) {
    return (
      <div className="card" style={{ padding: 20 }}>
        <h3 style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 0, marginBottom: 8, fontSize: 15 }}>
          <Brain size={18} style={{ color: 'var(--accent)' }} />
          {t('cameraMcpPanel.title')}
        </h3>
        <p style={{ color: 'var(--text-secondary)', fontSize: 13, margin: 0 }}>
          {t('cameraMcpPanel.unsupported')}
        </p>
      </div>
    )
  }

  const active = state.enabled && state.token_valid
  const tools = state.tools ?? []

  return (
    <div className="card" style={{ padding: 20 }}>
      <h3 style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 0, marginBottom: 8, fontSize: 15 }}>
        <Brain size={18} style={{ color: active ? 'var(--success)' : 'var(--accent)' }} />
        {t('cameraMcpPanel.title')}
      </h3>
      <p style={{ color: 'var(--text-secondary)', fontSize: 13, marginTop: 0, marginBottom: 14 }}>
        {t('cameraMcpPanel.hint')}
      </p>

      <div style={{ display: 'flex', flexDirection: 'column', gap: 6, fontSize: 13, marginBottom: 14 }}>
        <div>
          <span style={{ color: 'var(--text-secondary)' }}>{t('cameraMcpPanel.stateLabel')}: </span>
          <span style={{ color: state.enabled ? 'var(--success)' : 'var(--text-secondary)' }}>
            {state.enabled ? t('cameraMcpPanel.enabledOn') : t('cameraMcpPanel.enabledOff')}
          </span>
        </div>
        <div>
          <span style={{ color: 'var(--text-secondary)' }}>{t('cameraMcpPanel.tokenLabel')}: </span>
          <span
            style={{
              color: state.token_valid
                ? 'var(--success)'
                : state.has_token
                  ? 'var(--warning, #d90)'
                  : 'var(--text-secondary)',
            }}
          >
            {state.token_valid
              ? t('cameraMcpPanel.tokenOk')
              : state.has_token
                ? t('cameraMcpPanel.tokenInvalid')
                : t('cameraMcpPanel.tokenMissing')}
          </span>
        </div>
      </div>

      {tools.length > 0 && (
        <div style={{ marginBottom: 14 }}>
          <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 6 }}>
            {t('cameraMcpPanel.tools')}
          </div>
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
            {tools.map((tool) => (
              <span
                key={tool.name}
                title={tool.description || ''}
                style={{
                  fontSize: 12,
                  fontFamily: 'monospace',
                  padding: '2px 8px',
                  borderRadius: 10,
                  border: '1px solid var(--border)',
                  background: 'rgba(150,150,150,0.12)',
                }}
              >
                {tool.name}
              </span>
            ))}
          </div>
        </div>
      )}

      {state.url && (
        <div style={{ fontSize: 12, color: 'var(--text-secondary)', marginBottom: 14 }}>
          <div>
            {t('cameraMcpPanel.url')}: <code style={{ fontFamily: 'monospace' }}>{state.url}</code>
          </div>
          <div style={{ marginTop: 4, fontSize: 11 }}>{t('cameraMcpPanel.urlHint')}</div>
        </div>
      )}

      {(error || state.error) && (
        <div style={{ fontSize: 12, color: 'var(--danger, #d33)', marginBottom: 12 }}>
          {error || state.error}
        </div>
      )}

      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
        {active ? (
          <button className="btn btn-outline btn-sm" disabled={busy} onClick={() => void disable()}>
            {busy ? <Loader2 size={14} className="spin" /> : <Power size={14} />}
            {t('cameraMcpPanel.disable')}
          </button>
        ) : (
          <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void enable()}>
            {busy ? <Loader2 size={14} className="spin" /> : <Power size={14} />}
            {t('cameraMcpPanel.enable')}
          </button>
        )}
        <button className="btn btn-outline btn-sm" disabled={busy} onClick={() => void load()}>
          <RefreshCw size={14} />
          {t('cameraMcpPanel.refresh')}
        </button>
      </div>
    </div>
  )
}
