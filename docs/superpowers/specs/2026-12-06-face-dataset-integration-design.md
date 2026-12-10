# Единая картотека лиц в NVR — дизайн

## Намерение

Свести распознавание лиц, набор сэмплов и карточку человека в один сервис — форк NVR. Все остальные сервисы остаются, но перестают дублировать галерею лиц: демон захвата и шлюз получают распознавание через API NVR, identity оставляет только голос.

## Что уже проверено в коде

- NVR: `ai-detector/recognition.py` использует InsightFace `buffalo_l`; `FaceProbe` содержит `embedding`, `bbox`, `det_score`.
- NVR: `ai.face.embed` — NATS-запрос «снимок → один вектор» (`backend/internal/nats/face_embedder.go`), ответ `{vector, dim, found, error}`.
- NVR: в БД один вектор на лицо (`known_faces.embedding`, `REAL[]`), `MatchFace` сравнивает косинус с порогом из настроек, кэш 30 с без инвалидации.
- Наш API :8090: набор `(K,512)` на человека, максимум косинуса, пороги `det_score>=0.6`, размер>=60 px, `blur>=20`, яркость 30..235, дедуп 0.98, запрет чужого лица >=0.6, лимит 8 (в живом compose 24).
- Потребители контракта :8090: `face_capture_daemon.py` (`/health`, `/detect`), `voice_gateway/face_events.py` (`/recognize`), `identity/engines.py` (`/recognize`, `/enroll`, `/enroll/{name}`), `face-captures/scripts/retrain.py` (pthread-файлы `known_faces/*.npy`).

## Решения

1. Добавить миграцию `069_face_samples` (064 уже занята upstream api_keys) с таблицей `face_samples` (`REAL[]`, путь оригинала и миниатюры, качество, источник, время). Старый `known_faces.embedding` остаётся репрезентативным вектором для старых путей (appearances) и запасным при пустом наборе.
2. `RecognitionService` грузит все сэмплы и сравнивает по максимуму; `InvalidateFaces()` вызывается после любой записи.
3. Добавить NATS `ai.face.analyze` в ai-detector: несколько лиц на кадре с-quality метриками; пустой результат и «модель не готова» — разные ответы.
4. Новый integration-префикс `/api/v1/integration/faces` с отдельным токеном (`FACE_API_TOKEN`, пустой = отказ). Эндпоинты: `detect`, `recognize`, `samples` (POST/GET/DELETE), `samples/{id}/photo`, `samples/from-event/{event_id}`.
5. identity остаётся хранителем голоса и проксирует карточки NVR; шлюз и демон захвата меняют только `FACE_API_URL`.
6. Удаление дублей (`face-recognition`, `face-retrain`, локальная фото-галерея identity) — только после ворот проверки на реальных кадрах.

## Ворота проверки

- Тест на максимум по сэмплам и на инвалидацию кэша.
- Тест контракта `/recognize` на существующих кадрах против эталонных ответов :8090 (имена, confidence, bbox).
- Тест «модель не готова» ≠ «лица нет».
- Тест fail-closed при пустом токене.
- Только после этого — смена URL в трёх сервисах и остановка старых контейнеров под профилем `legacy`.

## Явные не-цели

- Миграция wake word и голосовых событий в NVR — отдельный этап.
- Перенос уведомлений/Telegram и приветствий в NVR — не делается.
- Изменение камер (volume, рестарты) — без явной команды пользователя не делается.
