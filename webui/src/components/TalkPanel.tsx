import { useState, useEffect, useRef, useCallback } from 'react'
import { useTranslation } from 'react-i18next'
import { useToast } from '../context/ToastContext'
import { usePermissions } from '../context/PermissionsContext'
import { Mic, MicOff, Loader2, Info } from 'lucide-react'

interface Props {
  cameraId: string
  /** Умеет ли камера принимать звук. Ложь — показываем пояснение. */
  backchannel: boolean
  speakerEnabled: boolean
  /**
   * Подтверждён ли динамик сервером.
   *
   * Тумблер «Разрешить передачу звука на камеру» правит ЧЕРНОВИК: оператор мог
   * включить его и не нажать «Сохранить». По черновику нельзя решить, что
   * настройка уже сохранена, поэтому запуск разговора смотрит именно сюда.
   */
  speakerPersisted?: boolean
  /**
   * Включить динамик камеры, если он ещё не сохранён включённым.
   *
   * Нужен, чтобы «начать разговор» работало одним нажатием: раньше кнопка
   * разговора была видна только при уже включённом динамике, и оператор
   * нажимал «Разговор», слышал тишину и только потом узнавал про второй
   * переключатель (жалоба пользователя 07.12.2026).
   */
  onEnableSpeaker?: () => Promise<boolean | void> | boolean | void
  /**
   * Команда от оболочки настольного приложения: true — начать разговор,
   * false — закончить. В браузере не передаётся вовсе.
   */
  talkWanted?: boolean
  /**
   * WHEP-адрес основного потока камеры (`/webrtc/<id>/whep`).
   *
   * Именно основной поток: обратный аудиоканал (`#backchannel=1`) есть только
   * у него, у субпотока его нет. Пусто — разговор недоступен.
   */
  webrtcUrl?: string
}

/** Сколько ждём сбора ICE-кандидатов перед отправкой оффера. */
const ICE_GATHER_TIMEOUT_MS = 3000

/**
 * Панель двусторонней связи: оператор говорит через микрофон,
 * звук уходит на динамик камеры.
 *
 * Звук передаётся по WebRTC, а не по частям через REST:
 *
 * - go2rtc принимает микрофон только у «зрительского» соединения (у того,
 *   что что-то принимает), и связывает его с обратным каналом камеры
 *   (`a=sendonly … audio-backchannel` в её SDP);
 * - публикация в отдельный путь `<id>_talk` не доходит до камеры вовсе:
 *   такого потока в go2rtc нет, и ffmpeg получал `Broken pipe`;
 * - WebRTC умеет подобрать кодек сам: камера ждёт G.711 µ-law, и браузер
 *   предлагает его в SDP вместе с Opus.
 *
 * Соединение отдельное от плеера: WHEP-обмен одноразовый, пересогласовать
 * уже играющую сессию через него нельзя, а плеер живёт своей жизнью.
 */
export default function TalkPanel({ cameraId, backchannel, speakerEnabled, speakerPersisted, onEnableSpeaker, talkWanted, webrtcUrl }: Props) {
  const toast = useToast()
  const { t } = useTranslation()
  const { can } = usePermissions()
  const [talking, setTalking] = useState(false)
  const [starting, setStarting] = useState(false)
  const [level, setLevel] = useState(0)

  const pcRef = useRef<RTCPeerConnection | null>(null)
  const micRef = useRef<MediaStream | null>(null)
  const analyserRef = useRef<AnalyserNode | null>(null)
  const ctxRef = useRef<AudioContext | null>(null)
  const levelTimerRef = useRef<number | null>(null)
  // Компонент мог размонтироваться, пока браузер спрашивал разрешение на
  // микрофон: тогда cleanup уже прошёл, и без этой отметки полученный поток
  // остался бы жить с горящим индикатором записи.
  const mountedRef = useRef(true)
  // Номер попытки запуска. Остановка, смена камеры и размонтирование его
  // увеличивают: продолжение после await не должно открывать микрофон, если
  // попытку уже отменили.
  const attemptRef = useRef(0)
  // Защёлка команды настольного приложения: провалившийся запуск возвращает
  // starting в false, команда остаётся true, и без защёлки эффект запускал бы
  // start() снова и снова.
  const wantedSeenRef = useRef<boolean | undefined>(undefined)

  /** Освобождает микрофон, соединение и индикатор уровня. */
  const cleanup = useCallback(() => {
    if (levelTimerRef.current !== null) {
      window.clearInterval(levelTimerRef.current)
      levelTimerRef.current = null
    }
    analyserRef.current = null
    void ctxRef.current?.close().catch(() => {})
    ctxRef.current = null

    micRef.current?.getTracks().forEach((t) => t.stop())
    micRef.current = null

    // Закрытие соединения снимает и потребителя в go2rtc, а вместе с ним
    // и сессию обратного канала на камере.
    pcRef.current?.close()
    pcRef.current = null

    setLevel(0)
  }, [])

  // При закрытии окна или смене камеры микрофон должен быть освобождён,
  // иначе браузер оставит индикатор записи включённым.
  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      cleanup()
    }
  }, [cameraId, cleanup])

  const start = async () => {
    // Право проверяется ДО побочных действий. Кнопку оно и так скрывает, но
    // команда из настольного приложения приходит мимо отрисовки: без этой
    // проверки запуск успел бы изменить настройки камеры и запросить микрофон
    // до отказа сервера.
    if (!can('audio.talk')) {
      toast.error(t('noRightsHint'))
      return
    }
    if (!backchannel) {
      toast.error(t('talkPanel.noBackchannel'))
      return
    }
    if (!webrtcUrl) {
      toast.error(t('talkPanel.startFailed'))
      return
    }
    const attempt = ++attemptRef.current
    // Попытка ещё актуальна: её не отменили и панель не размонтировалась.
    const current = () => attempt === attemptRef.current && mountedRef.current
    setStarting(true)
    try {
      // Динамик камеры включается сам при начале разговора: это условие
      // слышимости в интерфейсе, а не отдельное решение оператора.
      //
      // Best-effort, и НЕ причина не начинать разговор. Серверный путь
      // разговора (`StartTalk`) вообще не читает speaker_enabled: флаг
      // хранится для интерфейса, а слышимость определяет AudioOutput самой
      // камеры. Сохранить флаг может не каждый: PATCH настроек камеры
      // требует права cameras.manage, а на разговор достаточно audio.talk.
      // Поэтому неудачное сохранение (например, 403) даёт тост с ошибкой,
      // но не отнимает связь у того, кому она разрешена.
      if (!speakerPersisted) {
        await onEnableSpeaker?.()
        if (!current()) return
      }
      // Сначала спрашиваем разрешение на микрофон: без него начинать нечего.
      const mic = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          // Эхоподавление и шумодав важны: без них звук с динамика
          // вернётся в микрофон и создаст эхо.
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
      })
      micRef.current = mic
      if (!current()) {
        // Отменили, пока браузер спрашивал разрешение: микрофон не оставляем
        // включённым (cleanup уже мог пройти до получения потока).
        mic.getTracks().forEach((t) => t.stop())
        micRef.current = null
        return
      }

      const pc = new RTCPeerConnection({ iceServers: [] })
      pcRef.current = pc

      // Микрофон отдельной дорожкой «только отправка»: именно её go2rtc
      // связывает с обратным каналом камеры.
      mic.getTracks().forEach((track) => {
        pc.addTransceiver(track, { direction: 'sendonly' })
      })

      // И одна дорожка приёма. Без неё go2rtc считает соединение публикатором
      // (нам нечего у него принимать), а не зрителем, и микрофон никуда не
      // уходит. Сам звук здесь не проигрываем: его уже играет основной плеер.
      pc.addTransceiver('audio', { direction: 'recvonly' })

      const offer = await pc.createOffer()
      await pc.setLocalDescription(offer)
      await waitForIceGathering(pc)
      if (!current()) { cleanup(); return }

      const res = await fetch(withMicParam(webrtcUrl), {
        method: 'POST',
        headers: { 'Content-Type': 'application/sdp' },
        body: pc.localDescription?.sdp ?? '',
      })
      if (!res.ok) throw new Error(`WHEP ${res.status}`)

      await pc.setRemoteDescription({ type: 'answer', sdp: await res.text() })
      if (!current()) { cleanup(); return }

      // Индикатор уровня по самому микрофону: видно, что звук действительно идёт.
      const ctx = new AudioContext()
      ctxRef.current = ctx
      // Контекст создаётся «спящим», если start() пришёл не из нажатия
      // (команда от настольного приложения): без resume() анализатор
      // отдавал бы нули и шкала стояла бы на месте.
      void ctx.resume().catch(() => {})
      const source = ctx.createMediaStreamSource(mic)
      const analyser = ctx.createAnalyser()
      analyser.fftSize = 2048
      source.connect(analyser)
      analyserRef.current = analyser
      const buf = new Float32Array(analyser.fftSize)
      levelTimerRef.current = window.setInterval(() => {
        const a = analyserRef.current
        if (!a) return
        a.getFloatTimeDomainData(buf)
        let peak = 0
        for (let i = 0; i < buf.length; i++) {
          const v = Math.abs(buf[i])
          if (v > peak) peak = v
        }
        setLevel(peak)
      }, 100)

      setTalking(true)
      toast.success(t('talkPanel.started'))
    } catch (e: any) {
      cleanup()
      const msg = e?.name === 'NotAllowedError'
        ? t('talkPanel.micDenied')
        : t('talkPanel.startFailed')
      toast.error(msg)
    } finally {
      setStarting(false)
    }
  }

  const stop = () => {
    // Отменяем незавершённый запуск: его продолжение после await не должно
    // снова открыть микрофон.
    attemptRef.current += 1
    cleanup()
    setTalking(false)
    toast.success(t('talkPanel.finished'))
  }

  // Кнопка «Разговор» в заголовке окна настольного приложения переключает
  // связь снаружи страницы. Реагируем на смену команды, а не на нажатие:
  // страница может быть открыта после того, как кнопку уже нажали.
  //
  // Защёлка на команду обязательна: провалившийся запуск возвращает starting
  // в false, команда остаётся true, и эффект запускал бы start() снова и
  // снова — с повторными запросами настроек и тостами ошибок.
  useEffect(() => {
    if (talkWanted === undefined) return
    if (!backchannel) return // статус камеры ещё не пришёл
    if (wantedSeenRef.current === talkWanted) return
    wantedSeenRef.current = talkWanted

    if (talkWanted && !talking && !starting) {
      void start()
      return
    }

    if (!talkWanted && talking) {
      void stop()
    }
    // start и stop объявлены в этом же компоненте и пересоздаются при
    // каждой отрисовке: в зависимостях держим только команду и состояние
    // разговора, иначе эффект зациклился бы.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [talkWanted, talking, starting, backchannel])

  // Выключили передачу звука на камеру во время разговора: панель больше не
  // размонтируется (она видна всегда), поэтому остановку делаем явно.
  // Раньше её делало размонтирование.
  useEffect(() => {
    if (!speakerEnabled && talking) void stop()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [speakerEnabled, talking])

  // Камера не умеет принимать звук — показываем пояснение вместо кнопки,
  // чтобы оператор не искал несуществующую функцию.
  if (!backchannel) {
    return (
      <div style={{
        display: 'flex', alignItems: 'flex-start', gap: 8, padding: 12,
        borderRadius: 8, background: 'rgba(0,0,0,0.02)', fontSize: 13,
        color: 'var(--text-secondary)',
      }}>
        <Info size={16} style={{ flexShrink: 0, marginTop: 2 }} />
        <span>
          {t('talkPanel.noBackchannelHint')}
        </span>
      </div>
    )
  }

  // Микрофон в камеру — отдельное право: слушать звук и говорить в камеру
  // это разные действия по последствиям.
  if (!can('audio.talk')) {
    return (
      <div style={{
        display: 'flex', alignItems: 'flex-start', gap: 8, padding: 12,
        borderRadius: 8, background: 'rgba(0,0,0,0.02)', fontSize: 13,
        color: 'var(--text-secondary)',
      }}>
        <Info size={16} style={{ flexShrink: 0, marginTop: 2 }} />
        <span>{t('noRightsHint')}</span>
      </div>
    )
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
        <button
          className={`btn ${talking ? 'btn-danger' : 'btn-primary'} btn-sm`}
          onClick={talking ? stop : start}
          disabled={starting}
          style={{ minWidth: 160 }}
        >
          {starting ? (
            <Loader2 size={14} className="spin" />
          ) : talking ? (
            <MicOff size={14} />
          ) : (
            <Mic size={14} />
          )}
          {starting ? t('talkPanel.connecting') : talking ? t('talkPanel.stop') : t('talkPanel.start')}
        </button>

        {/* Индикатор уровня: видно, что микрофон действительно передаёт звук. */}
        {talking && (
          <div style={{
            flex: 1, height: 8, borderRadius: 4,
            background: 'var(--border)', overflow: 'hidden', maxWidth: 160,
          }}>
            <div style={{
              width: `${Math.min(100, level * 140)}%`,
              height: '100%',
              background: 'var(--success)',
              transition: 'width 0.08s linear',
            }} />
          </div>
        )}
      </div>

      {talking && (
        <p style={{ fontSize: 12, color: 'var(--text-secondary)', marginTop: 8 }}>
          {t('talkPanel.talkingLive')}
        </p>
      )}
    </div>
  )
}

/**
 * Добавляет к WHEP-адресу параметр кодека микрофона.
 *
 * Кодек называем явно, потому что камеры OpenIPC принимают G.711 (PCMU):
 * бэкенд передаёт параметр в go2rtc, а тот согласует кодек по SDP.
 */
function withMicParam(url: string): string {
  const u = new URL(url, window.location.origin)
  u.searchParams.set('mic', 'pcmu')
  return u.toString()
}

/**
 * Ждёт окончания сбора ICE-кандидатов: go2rtc не поддерживает trickle ICE,
 * и оффер без кандидатов получит успешный ответ, но соединение не встанет.
 */
function waitForIceGathering(pc: RTCPeerConnection): Promise<void> {
  if (pc.iceGatheringState === 'complete') return Promise.resolve()

  return new Promise((resolve) => {
    const finish = () => {
      pc.removeEventListener('icegatheringstatechange', check)
      clearTimeout(timer)
      resolve()
    }
    const check = () => {
      if (pc.iceGatheringState === 'complete') finish()
    }
    // Таймаут обязателен: в некоторых сетях сбор «зависает» на неотвечающем
    // интерфейсе, и без ограничения кнопка висела бы в «Подключение…».
    const timer = setTimeout(finish, ICE_GATHER_TIMEOUT_MS)
    pc.addEventListener('icegatheringstatechange', check)
  })
}
