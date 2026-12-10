# Голосовая картотека и глобальный выключатель

Единая картотека людей в NVR: у человека одна карточка (`known_faces`), к ней
привязаны датасет лиц (`face_samples`) и датасет голоса (`voice_samples`).
Отдельные сервисы `identity` и `speaker-id` для этого больше не нужны: профиль
хранит NVR, а голосовой вектор считает детектор.

## Как это устроено

```
камера/уттеранс ──► ai-detector: ai.voice.embed (CAMPPlus, 512-d)
                          │
                          ▼
                  backend: сравнение с voice_samples
                     │                 │
                     ▼                 ▼
        audio_events.metadata    /api/v1/integration/voice/identify
        (speaker, confidence)    (voice_gateway забирает person+honorific)
```

- **ai-detector** (`voice_embedding.py`): CAMPPlus перенесён из speaker-id.
  Препроцессинг совпадает до бита (пик 0.9 → Kaldi fbank 80 → mean-norm →
  TSTP → L2), поэтому старые записанные голоса остаются совместимыми.
- **backend**: таблица `voice_samples` хранит только эмбеддинги (аудио --
  это чужие разговоры, в базе ему не место), качество записи и источник.
  Сопоставление -- максимум косинуса по сэмплам человека (`VoiceService`).
- **audio_events**: на событии речи детектор присылает вектор, backend
  подписывает событие говорящим (`speaker`, `speaker_id`, `speaker_type`)
  и удаляет сам вектор из метаданных -- дальше он не нужен.
- **voice_gateway**: при вейке шлёт аудио уттеранса в NVR и получает
  `person` + `honorific` (путь совместим с прежним `/api/identify`).

## Глобальный выключатель

Одна переменная управляет всей надстройкой и в backend, и в ai-detector:

```
VOICE_REGISTRY_ENABLED=true
```

Выключено (`false`, пусто, любое другое значение) -- NVR ведёт себя как
апстрим:

- нет маршрутов `/api/v1/integration/voice/{identify,enroll,...}/samples`;
- нет совместимого фасада `/api/profiles` и `/api/identify`;
- речь в `audio_events` пишется без подписи говорящего;
- голосовая модель в детекторе не загружается вовсе.

Таблица миграции при этом остаётся: миграции применяются всегда, выключатель
управляет поведением, а не схемой. Чтобы вернуть прежний контур, достаточно
выставить `false` и перезапустить `backend` и `ai-detector`.

## API

Интеграционное (заголовок `X-Integration-Token` или `Bearer`, токен
`VOICE_API_TOKEN`):

| Метод | Путь | Назначение |
|---|---|---|
| POST | `/api/v1/integration/voice/identify` | аудио → кто говорит |
| POST | `/api/v1/integration/voice/enroll` | имя + аудиофайлы в галерею |
| GET | `/api/v1/integration/voice/{id}/samples` | сэмплы человека |
| DELETE | `/api/v1/integration/voice/{id}/samples/{sampleID}` | удалить сэмпл |

Совместимое с identity (тот же токен или Basic-логин панели):

| Метод | Путь |
|---|---|
| GET | `/api/profiles` |
| POST/DELETE | `/api/profiles/{key}` |
| POST | `/api/profiles/{key}/voice/enroll` |
| POST | `/api/identify` |

Интерфейс людей (JWT пользователя NVR):

| Метод | Путь |
|---|---|
| GET | `/api/v1/faces/{id}/voice/samples` |
| POST | `/api/v1/faces/{id}/voice/samples` |
| DELETE | `/api/v1/faces/{id}/voice/samples/{sampleID}` |

## Настройки

| Переменная | По умолчанию | Смысл |
|---|---|---|
| `VOICE_REGISTRY_ENABLED` | `false` | Глобальный выключатель |
| `VOICE_MATCH_THRESHOLD` | `0.4` | Порог узнавания |
| `VOICE_DEDUP_COSINE` | `0.95` | Дубль при приёме |
| `VOICE_CROSS_MATCH_LIMIT` | `0.6` | «Похоже на другого» |
| `VOICE_MAX_SAMPLES` | `24` | Предел сэмплов на человека |
| `VOICE_MIN_DURATION` | `1.0` | Минимальная длина записи, с |
| `VOICE_MIN_PEAK` | `300` | Минимальная громкость |
| `VOICE_MAX_CLIP` | `0.01` | Доля клипованных сэмплов |
| `VOICE_MODEL_PATH` | `/app/models/speaker_id/campplus_avg_model.pt` | Чекпойнт |
| `VOICE_DEVICE` | как `AI_DEVICE` | Устройство инференса |

## Где лежит чекпойнт

Том `speaker_models` (`/app/models/speaker_id`). Файл `campplus_avg_model.pt`
(63 МБ, SHA-256 `07abeeb5...f5b8d7`) кладётся один раз и переживает
пересборку образа.
