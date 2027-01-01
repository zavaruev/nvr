import { useTranslation } from 'react-i18next'

import type { TriggerType } from '../api/client'

/**
 * Бейджи триггеров события.
 *
 * Одно событие часто вызвано несколькими срабатываниями сразу: человек
 * (object), его лицо (face) и номер машины (plate), на которой он приехал.
 * Раньше журнал показывал только главное — остальные терялись, и понять по
 * записи, что в кадре было ещё и лицо, было нельзя.
 *
 * Класс объекта по умолчанию не показываем: он уже стоит рядом отдельной
 * колонкой с иконкой, и второй такой же бейдж только шумит.
 */
const TRIGGER_COLORS: Record<string, string> = {
  object: '#2f81f7',
  plate: '#34c759',
  line: '#06b6d4',
  face: '#bf5af2',
  acs: '#ff9f0a',
  audio: '#ff453a',
  speech: '#0ea5e9',
  speed: '#f59e0b',
  manual: '#8b98a5',
  always: '#8b98a5',
}

const TRIGGER_KEYS: Record<string, string> = {
  object: 'recordingsPage.triggers.object',
  plate: 'recordingsPage.triggers.plate',
  line: 'recordingsPage.triggers.line',
  face: 'recordingsPage.triggers.face',
  acs: 'recordingsPage.triggers.acs',
  audio: 'recordingsPage.triggers.audio',
  speech: 'recordingsPage.triggers.speech',
  speed: 'recordingsPage.triggers.speed',
  manual: 'recordingsPage.triggers.manual',
  always: 'recordingsPage.triggers.always',
}

export interface TriggerBadgesProps {
  triggers?: { type: TriggerType; detail?: string }[]
  /** Показывать бейдж класса объекта (по умолчанию скрыт). */
  showObject?: boolean
  /** Текст класса объекта: совпавший бейдж не дублируем. */
  objectClass?: string
}

export function TriggerBadges({ triggers, showObject = false, objectClass }: TriggerBadgesProps) {
  const { t } = useTranslation()
  if (!triggers || triggers.length === 0) return null

  const list = triggers.filter((tr) => {
    if (tr.type === 'object') {
      if (!showObject) return false
      // Класс уже показан рядом — второй такой же бейдж не нужен.
      if (objectClass && tr.detail === objectClass) return false
    }
    return true
  })
  if (list.length === 0) return null

  return (
    <span style={{ display: 'inline-flex', gap: 4, flexWrap: 'wrap', alignItems: 'center' }}>
      {list.map((tr, i) => {
        const color = TRIGGER_COLORS[tr.type] || '#8b98a5'
        const label = TRIGGER_KEYS[tr.type] ? t(TRIGGER_KEYS[tr.type]) : tr.type
        return (
          <span
            key={`${tr.type}-${i}`}
            title={tr.detail ? `${label}: ${tr.detail}` : label}
            style={{
              fontSize: 11,
              lineHeight: '16px',
              padding: '1px 6px',
              borderRadius: 4,
              background: `${color}26`,
              color,
              fontWeight: 600,
              whiteSpace: 'nowrap',
            }}
          >
            {label}
            {tr.detail ? `: ${tr.detail}` : ''}
          </span>
        )
      })}
    </span>
  )
}
