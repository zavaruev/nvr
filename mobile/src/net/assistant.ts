/**
 * Чат с системой из мобильного приложения.
 *
 * Отдельный модуль, а не методы ApiClient: часть запросов — не JSON, а
 * адреса для плеера (`react-native-video` играет по URI с заголовком
 * авторизации), и держать их рядом с остальными удобнее здесь.
 */

/** Файл, который помощник прислал в ответ. */
export interface AssistantMedia {
  kind: 'video' | 'photo';
  /** Подпись: камера, время и описание кадра. */
  caption: string;
  camera: string;
  /** Время события в ISO. */
  when: string;
  /** Идентификатор записи: по нему берётся клип. */
  recording_id?: string;
  /** Идентификатор события: по нему берётся снимок. */
  event_id?: string;
  /**
   * Живой кадр с камеры («посмотри, что сейчас») в base64.
   *
   * У него нет ни записи, ни события, а показать нужно именно тот кадр,
   * который описал помощник: отдельный запрос вернул бы уже другой.
   */
  image_base64?: string;
}

/**
 * Разобранная задача наблюдения.
 *
 * Сервер возвращает её, когда человек попросил сообщать о событии
 * («сообщи, когда увидишь номер 132»). Приложение показывает карточку,
 * а после согласия отправляет её на POST /watch-tasks. Адресат не
 * передаётся: сервер подставляет владельца токена.
 */
export interface WatchProposal {
  title: string;
  source_text: string;
  summary: string;
  detection_kinds: string[];
  object_classes: string[];
  colors: string[];
  camera_ids: string[];
  person_names: string[];
  face_ids: string[];
  match_types: string[];
  plate_patterns: { mode: string; value: string }[];
  cooldown_minutes: number;
  once: boolean;
  expires_at?: string;
}

/** Ответ помощника. */
export interface AssistantAnswer {
  text: string;
  media?: AssistantMedia;
  /** Задача наблюдения, ждущая подтверждения. */
  proposal?: WatchProposal;
}

/**
 * Адрес озвучки.
 *
 * Текст уходит в query: плеер не умеет POST, а ответ обычно короче
 * нескольких сотен символов.
 */
export function speechUrl(baseUrl: string, text: string): string {
  const base = baseUrl.replace(/\/+$/, '');
  return `${base}/api/v1/assistant/speech?text=${encodeURIComponent(text)}`;
}

/** Адрес файла, присланного помощником. */
export function mediaUrl(
  baseUrl: string,
  media: AssistantMedia,
): string | null {
  const base = baseUrl.replace(/\/+$/, '');
  if (media.kind === 'photo' && media.image_base64) {
    // Живой кадр пришёл в самом ответе: запрашивать его вторым разом
    // незачем — картинка была бы уже другой.
    return `data:image/jpeg;base64,${media.image_base64}`;
  }
  if (media.kind === 'video' && media.recording_id) {
    return `${base}/api/v1/assistant/media/recording/${media.recording_id}`;
  }
  if (media.kind === 'photo' && media.event_id) {
    return `${base}/api/v1/assistant/media/event/${media.event_id}`;
  }
  return null;
}
