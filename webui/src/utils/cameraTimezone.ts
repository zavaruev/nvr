/**
 * Утилиты работы с часовым поясом камеры в плеере, на шкале времени и OSD.
 *
 * Зачем отдельный модуль: архивные метки на сервере хранятся в UTC, а
 * группировка суток на бэкенде идёт в часовом поясе камеры (или сервера).
 * Если браузер оператора находится в другом часовом поясе и использует
 * локальные Date#getHours(), сутки сдвигаются и архив «обрывается» раньше
 * полуночи камеры, а время под видео расходится с OSD.
 */

export interface CameraTimezoneOption {
  value: string
  offset: string
  cityKey: string
}

/**
 * Основные часовые пояса IANA (Россия, СНГ и UTC) для выбора в настройках камеры.
 * В интерфейсе к этому списку всегда добавляется вариант «По умолчанию (пояс сервера)».
 */
export const CAMERA_TIMEZONES: CameraTimezoneOption[] = [
  { value: 'UTC', offset: 'UTC+0', cityKey: 'utc' },
  { value: 'Europe/Kaliningrad', offset: 'UTC+2', cityKey: 'kaliningrad' },
  { value: 'Europe/Moscow', offset: 'UTC+3', cityKey: 'moscow' },
  { value: 'Europe/Minsk', offset: 'UTC+3', cityKey: 'minsk' },
  { value: 'Europe/Samara', offset: 'UTC+4', cityKey: 'samara' },
  { value: 'Asia/Tbilisi', offset: 'UTC+4', cityKey: 'tbilisi' },
  { value: 'Asia/Yerevan', offset: 'UTC+4', cityKey: 'yerevan' },
  { value: 'Asia/Baku', offset: 'UTC+4', cityKey: 'baku' },
  { value: 'Asia/Yekaterinburg', offset: 'UTC+5', cityKey: 'yekaterinburg' },
  { value: 'Asia/Tashkent', offset: 'UTC+5', cityKey: 'tashkent' },
  { value: 'Asia/Almaty', offset: 'UTC+5', cityKey: 'almaty' },
  { value: 'Asia/Omsk', offset: 'UTC+6', cityKey: 'omsk' },
  { value: 'Asia/Bishkek', offset: 'UTC+6', cityKey: 'bishkek' },
  { value: 'Asia/Krasnoyarsk', offset: 'UTC+7', cityKey: 'krasnoyarsk' },
  { value: 'Asia/Novosibirsk', offset: 'UTC+7', cityKey: 'novosibirsk' },
  { value: 'Asia/Irkutsk', offset: 'UTC+8', cityKey: 'irkutsk' },
  { value: 'Asia/Yakutsk', offset: 'UTC+9', cityKey: 'yakutsk' },
  { value: 'Asia/Vladivostok', offset: 'UTC+10', cityKey: 'vladivostok' },
  { value: 'Asia/Magadan', offset: 'UTC+11', cityKey: 'magadan' },
  { value: 'Asia/Kamchatka', offset: 'UTC+12', cityKey: 'kamchatka' },
]

const partsFormatters = new Map<string, Intl.DateTimeFormat>()
const clockFormatters = new Map<string, Intl.DateTimeFormat>()

function pad(n: number): string {
  return n < 10 ? `0${n}` : String(n)
}

function getPartsFormatter(timeZone: string): Intl.DateTimeFormat | null {
  if (!timeZone || timeZone === 'Local') return null
  let fmt = partsFormatters.get(timeZone)
  if (!fmt) {
    try {
      fmt = new Intl.DateTimeFormat('en-US', {
        timeZone,
        year: 'numeric',
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
        hourCycle: 'h23',
      })
      partsFormatters.set(timeZone, fmt)
    } catch {
      return null
    }
  }
  return fmt
}

function zonedWallParts(
  ms: number,
  timeZone: string,
): { year: number; month: number; day: number; hour: number; minute: number; second: number } | null {
  const fmt = getPartsFormatter(timeZone)
  if (!fmt) return null
  const parts = fmt.formatToParts(new Date(ms))
  const get = (type: Intl.DateTimeFormatPartTypes) => {
    const val = parts.find((p) => p.type === type)?.value
    return val ? Number(val) : NaN
  }
  const year = get('year')
  const month = get('month')
  const day = get('day')
  const hour = get('hour') % 24
  const minute = get('minute')
  const second = get('second')
  if ([year, month, day, hour, minute, second].some((v) => !Number.isFinite(v))) {
    return null
  }
  return { year, month, day, hour, minute, second }
}

/** Возвращает текущее смещение заданного пояса IANA в секундах от UTC. */
export function zoneOffsetSecondsAt(ms: number, timeZone?: string): number | null {
  if (!timeZone || timeZone === 'Local') return null
  const p = zonedWallParts(ms, timeZone)
  if (!p) return null
  const asUtc = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second, 0)
  // Округляем до целой минуты, отбрасывая миллисекунды исходной отметки ms.
  return Math.round((asUtc - Math.floor(ms / 1000) * 1000) / 1000)
}

/** Текущая дата YYYY-MM-DD в поясе камеры/сервера. */
export function todayIsoInZone(timeZone?: string, offsetSec?: number, nowMs = Date.now()): string {
  if (timeZone && timeZone !== 'Local') {
    const p = zonedWallParts(nowMs, timeZone)
    if (p) {
      return `${p.year}-${pad(p.month)}-${pad(p.day)}`
    }
  }
  if (offsetSec !== undefined && Number.isFinite(offsetSec)) {
    const shifted = new Date(nowMs + offsetSec * 1000)
    return `${shifted.getUTCFullYear()}-${pad(shifted.getUTCMonth() + 1)}-${pad(shifted.getUTCDate())}`
  }
  const local = new Date(nowMs)
  return `${local.getFullYear()}-${pad(local.getMonth() + 1)}-${pad(local.getDate())}`
}

/** Вычисляет epoch ms полуночи YYYY-MM-DD 00:00:00 в указанном поясе. */
function zonedMidnightMs(
  year: number,
  month: number,
  day: number,
  timeZone?: string,
  offsetSec?: number,
): number {
  const targetAsUtc = Date.UTC(year, month - 1, day, 0, 0, 0, 0)
  if (timeZone && timeZone !== 'Local') {
    // Две итерации компенсируют возможный переход на летнее/зимнее время.
    let guess = targetAsUtc
    for (let i = 0; i < 2; i++) {
      const p = zonedWallParts(guess, timeZone)
      if (!p) {
        guess = NaN
        break
      }
      const wallAsUtc = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second, 0)
      const diff = targetAsUtc - wallAsUtc
      if (diff === 0) break
      guess += diff
    }
    if (Number.isFinite(guess)) return guess
  }
  if (offsetSec !== undefined && Number.isFinite(offsetSec)) {
    return targetAsUtc - offsetSec * 1000
  }
  return new Date(year, month - 1, day, 0, 0, 0, 0).getTime()
}

/** Границы выбранных суток [dayStartMs, dayEndMs) в поясе камеры/сервера. */
export function dayBoundsInZone(
  dateStr: string,
  timeZone?: string,
  offsetSec?: number,
): { dayStartMs: number; dayEndMs: number } {
  const [y, m, d] = dateStr.split('-').map(Number)
  const year = y || new Date().getFullYear()
  const month = m || 1
  const day = d || 1
  return {
    dayStartMs: zonedMidnightMs(year, month, day, timeZone, offsetSec),
    dayEndMs: zonedMidnightMs(year, month, day + 1, timeZone, offsetSec),
  }
}

/** Форматирует настенное время (ЧЧ:ММ или ЧЧ:ММ:СС) в поясе камеры/сервера. */
export function formatClockInZone(
  ms: number,
  withSeconds = false,
  timeZone?: string,
  offsetSec?: number,
): string {
  if (timeZone && timeZone !== 'Local') {
    const key = `${timeZone}|${withSeconds ? 'hms' : 'hm'}`
    let fmt = clockFormatters.get(key)
    if (!fmt) {
      try {
        fmt = new Intl.DateTimeFormat('ru-RU', {
          timeZone,
          hour: '2-digit',
          minute: '2-digit',
          ...(withSeconds ? { second: '2-digit' } : {}),
          hourCycle: 'h23',
        })
        clockFormatters.set(key, fmt)
      } catch {
        fmt = undefined
      }
    }
    if (fmt) return fmt.format(new Date(ms))
  }
  if (offsetSec !== undefined && Number.isFinite(offsetSec)) {
    const shifted = new Date(ms + offsetSec * 1000)
    const hm = `${pad(shifted.getUTCHours())}:${pad(shifted.getUTCMinutes())}`
    return withSeconds ? `${hm}:${pad(shifted.getUTCSeconds())}` : hm
  }
  const d = new Date(ms)
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  return withSeconds ? `${hm}:${pad(d.getSeconds())}` : hm
}

/** Короткая метка смещения пояса (например, «UTC+5»). */
export function formatZoneBadge(
  timeZone?: string,
  offsetSec?: number,
  refMs = Date.now(),
): string {
  const sec =
    offsetSec !== undefined && Number.isFinite(offsetSec)
      ? offsetSec
      : zoneOffsetSecondsAt(refMs, timeZone)
  if (sec === null || sec === undefined || !Number.isFinite(sec)) {
    return ''
  }
  const sign = sec >= 0 ? '+' : '-'
  const abs = Math.abs(Math.round(sec))
  const hours = Math.floor(abs / 3600)
  const mins = Math.floor((abs % 3600) / 60)
  if (mins === 0) return `UTC${sign}${hours}`
  return `UTC${sign}${hours}:${pad(mins)}`
}
