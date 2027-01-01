import { useState, useEffect, useCallback } from 'react'
import { useTranslation } from 'react-i18next'
import { audioAPI, type AudioSettings, type AudioStatus } from '../api/client'
import { useToast } from '../context/ToastContext'
import { usePermissions } from '../context/PermissionsContext'
import TalkPanel from './TalkPanel'
import SpeakPanel from './SpeakPanel'
import { Volume2, VolumeX, Mic, MicOff, Loader2, Activity, Save } from 'lucide-react'

interface Props {
  cameraId: string
  /**
   * Команда от оболочки настольного приложения: true — включить разговор,
   * false — выключить. undefined означает обычный браузер.
   */
  talkWanted?: boolean
  /**
   * WHEP-адрес основного потока камеры. Нужен панели разговора: обратный
   * аудиоканал есть только у основного потока.
   */
  webrtcUrl?: string
  /**
   * Включена ли камера в NVR. Выключенной камере голосовой шлюз не нужен:
   * её поток не поднят, и комната шлюза осталась бы глухой. Бэкенд это тоже
   * проверяет — блокировка здесь только показывает причину заранее.
   */
  cameraEnabled?: boolean
  /** Имя камеры: оно же имя комнаты в голосовом шлюзе. */
  cameraName?: string
}

/**
 * Панель настроек звука камеры.
 *
 * Показывает состояние звуковой дорожки (какой кодек отдаёт камера и идёт ли
 * перекодирование) и позволяет включить/выключить звук, задать громкость
 * и подготовить детекцию звуковых событий.
 */
export default function AudioSettingsPanel({
  cameraId, talkWanted, webrtcUrl, cameraEnabled = true, cameraName = '',
}: Props) {
  const toast = useToast()
  const { t } = useTranslation()
  // Настройки звука — часть конфигурации камеры: правка требует права на
  // управление камерами. Прослушивание (audio.listen) открывает вкладку, но
  // сохранение без этого права сервер отклонит — поэтому панель заранее
  // показывает режим «только чтение», а не даёт нажать «Сохранить» впустую.
  const { can } = usePermissions()
  const canEdit = can('cameras.manage')
  const [settings, setSettings] = useState<AudioSettings | null>(null)
  const [status, setStatus] = useState<AudioStatus | null>(null)
  // Статус грузится отдельно от настроек: он ждёт ответа камеры.
  const [statusLoading, setStatusLoading] = useState(true)
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [dirty, setDirty] = useState(false)
  // Последнее ПОДТВЕРЖДЁННОЕ сервером значение динамика. Тумблер ниже правит
  // черновик: оператор мог включить его и не нажать «Сохранить», поэтому по
  // черновику нельзя решить, что настройка уже записана.
  const [speakerSaved, setSpeakerSaved] = useState(false)

  const load = useCallback(async () => {
    try {
      // Настройки читаются из базы и приходят мгновенно, а статус — это
      // проба камеры (ffprobe по RTSP): на выключенной камере она ждёт
      // таймаута десятки секунд. Поэтому сначала показываем настройки, а
      // статус догружаем отдельно — иначе вкладка «Звук» открывалась бы
      // пустым «Загрузка…» на каждой offline-камере.
      const settingsRes = await audioAPI.getSettings(cameraId)
      setSettings(settingsRes.data)
      setSpeakerSaved(!!settingsRes.data.speaker_enabled)
      setDirty(false)
      setLoading(false)
      setStatusLoading(true)
      audioAPI.status(cameraId)
        .then((st) => setStatus(st.data))
        .catch(() => setStatus(null))
        .finally(() => setStatusLoading(false))
    } catch {
      toast.error(t('audioPanel.loadFailed'))
      setLoading(false)
    }
  }, [cameraId, toast, t])

  useEffect(() => { load() }, [load])

  const patch = (p: Partial<AudioSettings>) => {
    setSettings((prev) => (prev ? { ...prev, ...p } : prev))
    setDirty(true)
  }

  // Переопределения комнаты правятся целым объектом: пустое значение
  // УДАЛЯЕТ ключ (это значит «по умолчанию шлюза»), а не хранит пустую
  // строку, которую шлюз принял бы за настоящую настройку.
  const patchVoice = (key: string, value: unknown) => {
    if (!settings) return
    const next: Record<string, unknown> = { ...(settings.voice_gateway_settings || {}) }
    if (value === '' || value === undefined || value === null) delete next[key]
    else next[key] = value
    patch({ voice_gateway_settings: next })
  }

  const save = async () => {
    if (!settings) return
    setSaving(true)
    try {
      const updated = await audioAPI.updateSettings(cameraId, {
        has_microphone: settings.has_microphone,
        enabled: settings.enabled,
        volume: settings.volume,
        source_codec: settings.source_codec,
        transcode: settings.transcode,
        detect_audio: settings.detect_audio,
        detect_speech: settings.detect_speech,
        audio_events: settings.audio_events,
        audio_threshold: settings.audio_threshold,
        speaker_enabled: settings.speaker_enabled,
        speaker_codec: settings.speaker_codec,
        voice_gateway_enabled: settings.voice_gateway_enabled,
        voice_gateway_settings: settings.voice_gateway_settings,
      })
      setSettings(updated.data)
      setSpeakerSaved(!!updated.data.speaker_enabled)
      setDirty(false)
      toast.success(t('audioPanel.saved'))
      // Статус мог измениться (запустилось или остановилось перекодирование),
      // поэтому перечитываем его после сохранения.
      audioAPI.status(cameraId).then((r) => setStatus(r.data)).catch(() => {})
    } catch {
      toast.error(t('audioPanel.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  // Включает динамик камеры сам, по кнопке начала разговора.
  //
  // Зачем: без динамика звук в камеру не уходит, а отдельный переключатель
  // оператор замечает только после тишины в ответ (жалоба 07.12.2026).
  // Сохраняем сразу и ТОЛЬКО это поле: API обновляет частично (COALESCE в
  // репозитории), поэтому несохранённые правки других полей не задеваются,
  // а локальное состояние сливается по одному полю, а не заменяется
  // ответом сервера целиком.
  //
  // Возвращает false, если включить не удалось (но разговор из-за этого не
  // прерывается: см. TalkPanel.start).
  const enableSpeaker = async (): Promise<boolean> => {
    if (!settings) return false
    // Смотрим на СОХРАНЁННОЕ значение, а не на черновик: включённый, но не
    // сохранённый тумблер иначе выглядел бы как уже записанная настройка, и
    // после перезагрузки она снова оказалась бы выключенной.
    if (speakerSaved) return true
    try {
      await audioAPI.updateSettings(cameraId, { speaker_enabled: true })
      setSettings((prev) => (prev ? { ...prev, speaker_enabled: true } : prev))
      setSpeakerSaved(true)
      toast.success(t('audioPanel.speakerAutoOn'))
      return true
    } catch {
      toast.error(t('audioPanel.saveFailed'))
      return false
    }
  }

  if (loading) {
    return (
      <div style={{ padding: 24, textAlign: 'center', color: 'var(--text-secondary)' }}>
        <Loader2 size={20} className="spin" /> {t('audioPanel.loading')}
      </div>
    )
  }

  if (!settings) {
    return <p style={{ color: 'var(--text-secondary)' }}>{t('audioPanel.unavailable')}</p>
  }

  const codecLabel: Record<string, string> = {
    pcm_alaw: 'G.711 A-law',
    pcm_mulaw: 'G.711 µ-law',
    g711: 'G.711',
    opus: 'Opus',
    aac: 'AAC',
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 16 }}>
        <h3 style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 15, margin: 0 }}>
          <Volume2 size={18} style={{ color: 'var(--accent)' }} />
          {t('audioPanel.title')}
        </h3>
        <button
          className="btn btn-primary btn-sm"
          onClick={save}
          disabled={!dirty || saving || !canEdit}
          title={canEdit ? undefined : t('audioPanel.readOnlyHint')}
        >
          {saving ? <Loader2 size={14} className="spin" /> : <Save size={14} />}
          {t('audioPanel.save')}
        </button>
      </div>

      {!canEdit && (
        <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: -8, marginBottom: 12 }}>
          {t('audioPanel.readOnlyHint')}
        </p>
      )}

      {/* Состояние потока — важнее всего для диагностики: показывает, какой
          кодек отдаёт камера и работает ли перекодирование в AAC. */}
      <div style={{ marginBottom: 20, padding: 12, background: 'rgba(0,0,0,0.02)', borderRadius: 8 }}>
        <StatusRow
          label={t('audioPanel.rowTrack')}
          value={statusLoading
            ? <span style={{ color: 'var(--text-secondary)' }}>…</span>
            : status?.available
              ? <span style={{ color: 'var(--success)' }}>{t('audioPanel.yes')}</span>
              : <span style={{ color: 'var(--text-secondary)' }}>{t('audioPanel.no')}</span>}
        />
        <StatusRow
          label={t('audioPanel.rowCameraCodec')}
          value={<span style={{ fontFamily: 'monospace' }}>
            {status?.codec ? (codecLabel[status.codec] || status.codec) : '—'}
          </span>}
        />
        <StatusRow
          label={t('audioPanel.rowTranscoding')}
          value={statusLoading
            ? <span style={{ color: 'var(--text-secondary)' }}>…</span>
            : status?.transcoding
              ? <span style={{ display: 'flex', alignItems: 'center', gap: 6, color: 'var(--success)' }}>
                  <Activity size={14} /> {t('audioPanel.transcodingNow')}
                </span>
              : <span style={{ color: 'var(--text-secondary)' }}>
                  {settings.transcode ? t('audioPanel.transcodingStopped') : t('audioPanel.transcodingNotNeeded')}
                </span>}
        />
        <StatusRow
          label={t('audioPanel.rowAudio')}
          value={statusLoading
            ? <span style={{ color: 'var(--text-secondary)' }}>…</span>
            : status?.audio_available
              ? <span style={{ color: 'var(--success)' }}>{t('audioPanel.audioPlaying')}</span>
              : <span style={{ color: 'var(--warning)' }}>{t('audioPanel.audioUnavailable')}</span>}
        />
      </div>

      {/* Основные переключатели */}
      <div style={{ display: 'flex', flexDirection: 'column', gap: 12, marginBottom: 20 }}>
        <Toggle
          label={t('audioPanel.micHasSound')}
          hint={t('audioPanel.micHasSoundHint')}
          checked={settings.has_microphone}
          onChange={(v) => patch({ has_microphone: v })}
          icon={settings.has_microphone ? <Mic size={16} /> : <MicOff size={16} />}
        />
        <Toggle
          label={t('audioPanel.enableSound')}
          hint={t('audioPanel.enableSoundHint')}
          checked={settings.enabled}
          onChange={(v) => patch({ enabled: v })}
          icon={settings.enabled ? <Volume2 size={16} /> : <VolumeX size={16} />}
        />
        <Toggle
          label={t('audioPanel.transcodeAac')}
          hint={t('audioPanel.transcodeAacHint')}
          checked={settings.transcode}
          onChange={(v) => patch({ transcode: v })}
        />
      </div>

      {/* Громкость */}
      <div style={{ marginBottom: 20 }}>
        <label style={{ display: 'flex', justifyContent: 'space-between', fontSize: 13, marginBottom: 6 }}>
          <span>{t('audioPanel.volume')}</span>
          <span style={{ color: 'var(--text-secondary)' }}>{Math.round(settings.volume * 100)}%</span>
        </label>
        <input
          type="range" min={0} max={1} step={0.05}
          value={settings.volume}
          onChange={(e) => patch({ volume: Number(e.target.value) })}
          style={{ width: '100%' }}
        />
      </div>

      {/* Детекция звука */}
      <h4 style={{ fontSize: 14, marginBottom: 10, paddingTop: 14, borderTop: '1px solid var(--border)' }}>
        {t('audioPanel.detectTitle')}
      </h4>
      <Toggle
        label={t('audioPanel.detectAudio')}
        hint={t('audioPanel.detectAudioHint')}
        checked={settings.detect_audio}
        onChange={(v) => patch({ detect_audio: v })}
      />

      <div style={{ marginTop: 12, marginBottom: 16 }}>
        <label style={{ display: 'flex', justifyContent: 'space-between', fontSize: 13, marginBottom: 6 }}>
          <span>{t('audioPanel.threshold')}</span>
          <span style={{ color: 'var(--text-secondary)' }}>{Math.round(settings.audio_threshold * 100)}%</span>
        </label>
        <input
          type="range" min={0} max={1} step={0.05}
          value={settings.audio_threshold}
          onChange={(e) => patch({ audio_threshold: Number(e.target.value) })}
          disabled={!settings.detect_audio}
          style={{ width: '100%' }}
        />
        <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 4 }}>
          {t('audioPanel.thresholdHint')}
        </p>
      </div>

      {/* Голосовой шлюз: камера становится комнатой шлюза. Галочка отдаёт
          шлюзу эту камеру через интеграционный API NVR, поэтому настройки
          комнаты живут здесь, рядом со звуком, а не в compose. */}
      <h4 style={{ fontSize: 14, marginBottom: 10, paddingTop: 14, borderTop: '1px solid var(--border)' }}>
        {t('audioPanel.voiceTitle')}
      </h4>
      <Toggle
        label={t('audioPanel.voiceEnable')}
        hint={cameraEnabled
          ? t('audioPanel.voiceEnableHint', { name: cameraName })
          : t('audioPanel.voiceCameraOff')}
        checked={settings.voice_gateway_enabled}
        onChange={(v) => patch({ voice_gateway_enabled: v })}
        disabled={!cameraEnabled || !canEdit}
      />
      {settings.voice_gateway_enabled && (
        <details style={{ marginTop: 12, marginLeft: 26 }}>
          <summary style={{ cursor: 'pointer', fontSize: 13, color: 'var(--text-secondary)' }}>
            {t('audioPanel.voiceAdvanced')}
          </summary>
          <div style={{ display: 'grid', gap: 12, marginTop: 12 }}>
            <label style={{ display: 'grid', gap: 4, fontSize: 13 }}>
              {t('audioPanel.voiceWakeWord')}
              <input
                className="input"
                value={String(settings.voice_gateway_settings?.wake_word ?? '')}
                placeholder={t('audioPanel.voiceWakeWordPlaceholder')}
                onChange={(e) => patchVoice('wake_word', e.target.value.trim())}
                style={{ maxWidth: 280 }}
              />
            </label>
            <label style={{ display: 'grid', gap: 4, fontSize: 13 }}>
              {t('audioPanel.voiceWakeModel')}
              <input
                className="input"
                value={String(settings.voice_gateway_settings?.wake_vosk_model ?? '')}
                placeholder={t('audioPanel.voiceWakeModelPlaceholder')}
                onChange={(e) => patchVoice('wake_vosk_model', e.target.value.trim())}
                style={{ maxWidth: 280 }}
              />
            </label>
            <label style={{ display: 'grid', gap: 4, fontSize: 13, maxWidth: 280 }}>
              {t('audioPanel.voiceFollowup')}
              <select
                className="input"
                value={String(settings.voice_gateway_settings?.followup ?? '')}
                onChange={(e) => patchVoice('followup', e.target.value)}
              >
                <option value="">{t('audioPanel.voiceFollowupDefault')}</option>
                <option value="none">{t('audioPanel.voiceFollowupNone')}</option>
                <option value="question">{t('audioPanel.voiceFollowupQuestion')}</option>
                <option value="all">{t('audioPanel.voiceFollowupAll')}</option>
              </select>
            </label>
            <Toggle
              label={t('audioPanel.voiceAttentionPip')}
              checked={settings.voice_gateway_settings?.attention_pip !== false}
              onChange={(v) => patchVoice('attention_pip', v)}
            />
            <Toggle
              label={t('audioPanel.voicePauseEndpoint')}
              checked={settings.voice_gateway_settings?.pause_endpoint === true}
              onChange={(v) => patchVoice('pause_endpoint', v)}
            />
            <Toggle
              label={t('audioPanel.voiceStreamingStt')}
              checked={settings.voice_gateway_settings?.streaming_stt === true}
              onChange={(v) => patchVoice('streaming_stt', v)}
            />
          </div>
        </details>
      )}

      {/* Распознавание речи: отдельный от детекции звука флаг — Whisper
          тяжелее классификатора и нужен там, где микрофон рядом с
          говорящим (домофон, вход), а не на всех камерах сразу. */}
      <Toggle
        label={t('audioPanel.detectSpeech')}
        hint={t('audioPanel.detectSpeechHint')}
        checked={settings.detect_speech}
        onChange={(v) => patch({ detect_speech: v })}
      />

      {/* Обратная связь (динамик камеры) */}
      <h4 style={{ fontSize: 14, marginBottom: 10, paddingTop: 14, borderTop: '1px solid var(--border)' }}>
        {t('audioPanel.talkbackTitle')}
      </h4>
      <Toggle
        label={t('audioPanel.speakerEnabled')}
        hint={t('audioPanel.speakerEnabledHint')}
        checked={settings.speaker_enabled}
        onChange={(v) => patch({ speaker_enabled: v })}
      />
      {settings.speaker_enabled && (
        <div style={{ marginTop: 12 }}>
          <label style={{ display: 'block', fontSize: 13, marginBottom: 6 }}>{t('audioPanel.speakerCodec')}</label>
          <select
            className="input"
            value={settings.speaker_codec}
            onChange={(e) => patch({ speaker_codec: e.target.value as AudioSettings['speaker_codec'] })}
            style={{ maxWidth: 240 }}
          >
            <option value="g711">{t('audioPanel.speakerCodecG711')}</option>
            <option value="aac">{t('audioPanel.speakerCodecAac')}</option>
          </select>
        </div>
      )}

      {/* Панель разговора: видна всегда (если камера умеет принимать звук).
          Динамик включается сам при начале разговора — см. enableSpeaker.
          Если камера не умеет принимать звук, панель объяснит это вместо
          неработающей кнопки. */}
      <div style={{ marginTop: 14, paddingTop: 14, borderTop: '1px solid var(--border)' }}>
        <TalkPanel
          cameraId={cameraId}
          backchannel={!!status?.backchannel}
          speakerEnabled={settings.speaker_enabled}
          speakerPersisted={speakerSaved}
          onEnableSpeaker={enableSpeaker}
          talkWanted={talkWanted}
          webrtcUrl={webrtcUrl}
        />
      </div>
	      <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 10 }}>
	        {t('audioPanel.backchannelHint')}
	      </p>

	      {/* Озвучка системой: текст, который синтезатор произносит на динамике
	          камеры. Отдельный блок ниже живой связи — это разные действия:
	          здесь микрофон не нужен, а фразу можно подготовить заранее. */}
	      <div style={{ marginTop: 14, paddingTop: 14, borderTop: '1px solid var(--border)' }}>
	        <h4 style={{ fontSize: 13, fontWeight: 600, marginBottom: 8 }}>
	          {t('speakPanel.title')}
	        </h4>
	        <SpeakPanel cameraId={cameraId} backchannel={!!status?.backchannel} />
	      </div>
	    </div>
	  )
	}

/** Строка «показатель — значение» в блоке состояния. */
function StatusRow({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div style={{
      display: 'flex', justifyContent: 'space-between', alignItems: 'center',
      padding: '6px 0', borderBottom: '1px solid var(--border)', fontSize: 13,
    }}>
      <span style={{ color: 'var(--text-secondary)' }}>{label}</span>
      <span>{value}</span>
    </div>
  )
}

/** Переключатель с подписью и пояснением под ней. */
function Toggle({
  label, hint, checked, onChange, icon, disabled = false,
}: {
  label: string
  hint?: string
  checked: boolean
  onChange: (v: boolean) => void
  icon?: React.ReactNode
  /** Заблокирован, когда действие всё равно будет отклонено сервером. */
  disabled?: boolean
}) {
  return (
    <label style={{
      display: 'flex', alignItems: 'flex-start', gap: 10,
      cursor: disabled ? 'not-allowed' : 'pointer', opacity: disabled ? 0.6 : 1,
    }}>
      <input
        type="checkbox"
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
        style={{ marginTop: 3, width: 16, height: 16, accentColor: 'var(--accent)', flexShrink: 0 }}
      />
      <span>
        <span style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 14 }}>
          {icon}
          {label}
        </span>
        {hint && (
          <span style={{ display: 'block', fontSize: 12, color: 'var(--text-secondary)', marginTop: 2 }}>
            {hint}
          </span>
        )}
      </span>
    </label>
  )
}
