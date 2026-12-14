/**
 * Описание машины из события — общее для журнала и поиска по архиву.
 *
 * Атрибуты приходят от модели двумя путями (серверное чтение номеров и
 * досчёт по снимку для камер с NPU), но в интерфейсе это одно и то же
 * описание, поэтому строка собирается в одном месте: иначе журнал и архив
 * показывали бы одни и те же данные по-разному.
 */
export interface VehicleDescription {
  make?: string
  model?: string
  body?: string
  kind?: string
  color?: string
  orientation?: string
  // Год выпуска — диапазоном: это оценка модели, а не точная дата.
  yearFrom?: number
  yearTo?: number
}

/**
 * Достаёт описание машины из метаданных события.
 *
 * Ключи с префиксом `vehicle_` — так их пишет модель: у события уже есть
 * свой `color` (доминирующий цвет выреза по другой палитре), и смешивать
 * два словаря в одном признаке нельзя.
 */
export function vehicleFromMetadata(
  meta: Record<string, unknown> | undefined | null,
): VehicleDescription | null {
  if (!meta) return null
  const text = (key: string) => {
    const value = meta[key]
    return typeof value === 'string' ? value.trim() : ''
  }
  const num = (key: string) => {
    const value = meta[key]
    return typeof value === 'number' && Number.isFinite(value) ? value : 0
  }
  // Тип кузова от IR-детектора номеров. «unknown» — это «не понял»,
  // а не признак: такой кадр показываем просто без кузова.
  const kind = text('vehicle_kind')
  const out: VehicleDescription = {
    make: text('vehicle_make'),
    model: text('vehicle_model'),
    body: text('vehicle_body'),
    kind: kind && kind.toLowerCase() !== 'unknown' ? kind : '',
    color: text('vehicle_color'),
    orientation: text('vehicle_orientation'),
    yearFrom: num('vehicle_year_from'),
    yearTo: num('vehicle_year_to'),
  }
  return vehicleAttrsText(out) ? out : null
}

/**
 * Переводит описание машины из ответа API (snake_case) в общий вид.
 *
 * В JSON мы отдаём поля как в базе (`year_from`), а собираем строку из
 * одного набора имён: иначе каждое место вывода помнило бы свой вариант
 * названий.
 */
export function vehicleFromApi(
  v:
    | {
        make?: string
        model?: string
        body?: string
        kind?: string
        color?: string
        orientation?: string
        year_from?: number
        year_to?: number
      }
    | null
    | undefined,
): VehicleDescription | null {
  if (!v) return null
  const out: VehicleDescription = {
    make: v.make,
    model: v.model,
    body: v.body,
    kind: v.kind,
    color: v.color,
    orientation: v.orientation,
    yearFrom: v.year_from,
    yearTo: v.year_to,
  }
  return vehicleAttrsText(out) ? out : null
}

/**
 * Собирает строку «марка модель · кузов · цвет · ракурс · год».
 *
 * Значения приходят от модели латиницей (white, Front) — так они и
 * сохраняются, и переводов для них нет намеренно: это данные, а не подписи
 * интерфейса. Порядок — от самого надёжного признака к самому спорному:
 * цвет и ракурс модель определяет увереннее, чем год.
 */
export function vehicleAttrsText(vehicle: VehicleDescription | null | undefined): string {
  if (!vehicle) return ''
  const parts: string[] = []
  const name = [vehicle.make, vehicle.model].map((x) => (x || '').trim()).filter(Boolean).join(' ')
  if (name) parts.push(name)
  // Кузов mm2 — точнее, чем грубый тип IR-детектора: показываем один.
  // Тип детектора спасает подпись, когда атрибутика выключена.
  if (vehicle.body) parts.push(vehicle.body)
  else if (vehicle.kind) parts.push(vehicle.kind)
  if (vehicle.color) parts.push(vehicle.color)
  if (vehicle.orientation) parts.push(vehicle.orientation)
  if (vehicle.yearFrom) {
    // Год выпуска модель отдаёт диапазоном, и часто он вырожденный
    // (2016–2016). В таком случае печатаем одно число: «2016–2016» читается
    // как ошибка вывода, а не как «выпуск 2016 года».
    const to = vehicle.yearTo && vehicle.yearTo !== vehicle.yearFrom
      ? `–${vehicle.yearTo}`
      : ''
    parts.push(`${vehicle.yearFrom}${to}`)
  }
  return parts.join(' · ')
}
