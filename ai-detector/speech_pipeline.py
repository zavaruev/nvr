"""Распознавание речи с камер: фразы, текст и события.

Как работает:
1. Захват — тот же `AudioCapture` (ffmpeg → PCM 16 кГц моно из go2rtc,
   основной путь `<id>` камеры; `_audio` создаётся только когда включено
   перекодирование для браузера), но с очередью блоков: речевому
   конвейеру нужен непрерывный поток, а не скользящее окно классификатора.
2. Сегментация (`SpeechSegmenter`): копим звук, пока он громче порога, и
   закрываем фразу после паузы. Без неё Whisper гонялся бы на каждые
   полторы секунды тишины: на пустом кадре он ещё и придумывает текст из
   субтитров («Спасибо за просмотр»).
3. Фразу распознаёт faster-whisper (тот же распознаватель, что у
   голосовых в Telegram), результат уходит в NATS: `cameras.<id>.speech`.
4. Бэкенд кладёт фразу в `audio_events` (`event_class='speech'`,
   `transcript`), откуда её видно в журнале и по ней будут работать
   сценарии.

Почему отдельно от детекции звука. У неё другой флаг (`detect_speech`),
другая цена (Whisper — не YAMNet) и другая область применения: речь
разбирать имеет смысл там, где микрофон рядом с говорящим (домофон, вход),
а не на всех камерах сразу.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import queue
import time
from collections import deque

import numpy as np

import base64

from audio_detection import AudioCapture, encode_wav, loudness_db
from speaker import SpeakerEmbedder

logger = logging.getLogger("ai-detector.speech")

SAMPLE_RATE = 16000

# Порог VAD по громкости (дБFS). Ниже — тишина или шум микрофона.
# Значение то же, что у отсечки тишины в детекции звука.
DEFAULT_VAD_DB = float(os.getenv("SPEECH_VAD_DB", "-45"))

# Насколько громче шумового фона должна быть речь.
#
# Нужно из-за разницы между камерами: у домофона шумовой фон оказался
# -48 дБ (медиана) с выбросами до -37, и жёсткий порог -45 дБ разбирал бы
# шум как речь без остановки. Поэтому фон измеряется сам, а порог считается
# от него; значение из окружения остаётся нижней границей.
DEFAULT_VAD_MARGIN_DB = float(os.getenv("SPEECH_VAD_MARGIN_DB", "8"))

# Кадр сегментации, мс. 100 мс — компромисс: короткие паузы внутри слова
# не рвут фразу, а конец фразы определяется с точностью до десятой доли.
FRAME_MS = 100

# Пауза, после которой фраза считается законченной.
SILENCE_MS = 700

# Минимальная длительность речи во фразе: одиночный хлопок или скрип
# распознавать нечего.
MIN_SPEECH_MS = 400

# Предел длины фразы: без него непрерывный разговор без паузы копился бы
# бесконечно и распознавался с задержкой в минуты.
MAX_PHRASE_MS = 12000

# Запас звука перед началом речи: первое слово не должно теряться.
PRE_ROLL_MS = 300

# Пауза перед перечитыванием настроек, сек.
CONFIG_INTERVAL = 5.0

# Сколько последних фраз камеры помним, чтобы не публиковать одно и то же
# дважды (Whisper на границе фразы иногда повторяет текст).
DEDUP_SECONDS = 5.0


def _frame_db(frame: np.ndarray) -> float:
    return loudness_db(frame)


class SpeechSegmenter:
    """Делит поток звука на фразы по громкости (VAD по энергии).

    Чистая логика без сети и моделей: поток блоков на вход, готовые фразы
    на выход. Так её можно проверить на синтетическом звуке.
    """

    def __init__(
        self,
        sample_rate: int = SAMPLE_RATE,
        threshold_db: float = DEFAULT_VAD_DB,
        margin_db: float = DEFAULT_VAD_MARGIN_DB,
        frame_ms: int = FRAME_MS,
        min_speech_ms: int = MIN_SPEECH_MS,
        max_phrase_ms: int = MAX_PHRASE_MS,
        silence_ms: int = SILENCE_MS,
        pre_roll_ms: int = PRE_ROLL_MS,
    ):
        self.sample_rate = sample_rate
        # threshold_db — нижняя граница (абсолютный минимум громкости),
        # margin_db — насколько речь должна превышать фоновый шум.
        self.threshold_db = threshold_db
        self.margin_db = margin_db
        self.frame_samples = max(1, int(sample_rate * frame_ms / 1000))
        self.min_loud_frames = max(1, int(min_speech_ms / max(1, frame_ms)))
        self.max_phrase_frames = max(1, int(max_phrase_ms / max(1, frame_ms)))
        self.silence_frames = max(1, int(silence_ms / max(1, frame_ms)))
        self.pre_roll_frames = max(0, int(pre_roll_ms / max(1, frame_ms)))

        # Хвост неполного кадра: блоки по 0.25 с и кадры по 0.1 с не
        # делятся нацело, и без хвоста часть звука терялась бы.
        self._rest = np.zeros(0, dtype=np.float32)
        self._pre: deque = deque(maxlen=self.pre_roll_frames)
        self._phrase: list[np.ndarray] = []
        self._loud_run = 0
        self._loud_frames = 0
        self._silence = 0
        self._in_speech = False
        # Оценка шумового фона (дБ): среднее с медленным сглаживанием,
        # обновляется только вне речи. None — ещё не измеряли.
        self._noise_db: float | None = None

    def feed(self, samples, now: float | None = None) -> list[dict]:
        """Добавляет звук и возвращает готовые фразы.

        Фраза — словарь: samples (моно float32 16 кГц), duration (сек),
        loudness_db (дБFS), ended_at (время получения последнего блока).
        """
        if samples is None or len(samples) == 0:
            return []
        if now is None:
            now = time.time()

        data = np.asarray(samples, dtype=np.float32)
        if self._rest.size:
            data = np.concatenate([self._rest, data])
        n = self.frame_samples
        usable = (len(data) // n) * n
        self._rest = data[usable:].copy()

        phrases: list[dict] = []
        for i in range(0, usable, n):
            phrase = self._process(data[i:i + n])
            if phrase is not None:
                phrase["ended_at"] = now
                phrases.append(phrase)
        return phrases

    def flush(self) -> list[dict]:
        """Закрывает незаконченную фразу (например, при остановке)."""
        if not self._in_speech:
            return []
        phrase = self._finish(drop_silence=False)
        if phrase is None:
            return []
        phrase["ended_at"] = time.time()
        return [phrase]

    def _limit(self) -> float:
        """Действующий порог громкости: выше шума, но не ниже нижней границы."""
        if self._noise_db is None:
            return self.threshold_db
        return max(self.threshold_db, self._noise_db + self.margin_db)

    def _track_noise(self, db: float) -> None:
        if self._noise_db is None:
            # Первый кадр может быть и речью (поток начался посреди фразы):
            # такой кадр за фон не считаем.
            self._noise_db = min(db, self.threshold_db)
            return
        self._noise_db += 0.05 * (db - self._noise_db)

    def _process(self, frame: np.ndarray) -> dict | None:
        db = _frame_db(frame)
        loud = db >= self._limit()

        if not self._in_speech:
            self._pre.append(frame)
            self._track_noise(db)
            if loud:
                self._loud_run += 1
                # Два громких кадра подряд (200 мс) — начало речи: одиночный
                # щелчок фразой не считается.
                if self._loud_run >= 2:
                    self._in_speech = True
                    self._phrase = list(self._pre)
                    self._pre.clear()
                    self._loud_frames = self._loud_run
                    self._loud_run = 0
                    self._silence = 0
            else:
                self._loud_run = 0
            return None

        self._phrase.append(frame)
        if loud:
            self._silence = 0
            self._loud_frames += 1
        else:
            self._silence += 1

        if self._silence >= self.silence_frames:
            return self._finish(drop_silence=True)
        if len(self._phrase) >= self.max_phrase_frames:
            # Длинный монолог режем: продолжение придёт следующей фразой.
            return self._finish(drop_silence=False)
        return None

    def _finish(self, drop_silence: bool) -> dict | None:
        frames = self._phrase
        if drop_silence and self._silence and self._silence < len(frames):
            frames = frames[:-self._silence]
        loud_frames = self._loud_frames

        self._in_speech = False
        self._phrase = []
        self._silence = 0
        self._loud_run = 0
        self._loud_frames = 0

        if loud_frames < self.min_loud_frames or not frames:
            return None
        data = np.concatenate(frames)
        return {
            "samples": data,
            "duration": round(len(data) / self.sample_rate, 2),
            "loudness_db": round(_frame_db(data), 1),
        }


class SpeechPipeline:
    """Слушает камеры с распознаванием речи и публикует текст фраз."""

    def __init__(
        self,
        nats_client,
        config_store,
        recognizer,
        go2rtc_host: str = "localhost:8554",
        threshold_db: float = DEFAULT_VAD_DB,
        language: str = "",
        embedder=None,
    ):
        self.nc = nats_client
        self.config_store = config_store
        self.recognizer = recognizer
        self.go2rtc_host = go2rtc_host
        self.threshold_db = threshold_db
        # Голосовой отпечаток (CAM++): отвечает на «кто сказал». Может быть
        # None — тогда речь распознаётся без определения говорящего.
        self.embedder = embedder
        # Пусто — язык распознавателя (русский по умолчанию): на короткой
        # фразе автоопределение языка врёт.
        self.language = language or ""
        self._captures: dict[str, AudioCapture] = {}
        self._queues: dict[str, queue.Queue] = {}
        self._segmenters: dict[str, SpeechSegmenter] = {}
        self._recent: dict[str, deque] = {}
        self._stop = asyncio.Event()
        self._loop: asyncio.AbstractEventLoop | None = None
        self._waiting_logged = False

    async def run(self) -> None:
        self._loop = asyncio.get_running_loop()
        if self.recognizer is None:
            logger.warning("распознавание речи недоступно: модель не загружена")
            return

        logger.info(
            f"конвейер распознавания речи запущен "
            f"(модель {self.recognizer.label}, порог {self.threshold_db:.0f} дБ)")

        # Модель голоса грузим в фоне: первое скачивание весов (28 МБ) не
        # должно задерживать приём звука, а без неё речь всё равно работает.
        if self.embedder is not None:
            asyncio.get_running_loop().run_in_executor(None, self.embedder.load)

        try:
            while not self._stop.is_set():
                try:
                    await self._sync_captures()
                    for camera_id in list(self._captures):
                        await self._drain(camera_id)
                except Exception as e:
                    logger.error(f"ошибка конвейера речи: {e}")
                await asyncio.sleep(0.3)
        finally:
            for capture in self._captures.values():
                capture.stop()
            self._captures.clear()

    def stop(self) -> None:
        self._stop.set()

    async def _sync_captures(self) -> None:
        wanted: set[str] = set()
        for camera_id, cfg in self.config_store.all_configs().items():
            if not getattr(cfg, "wants_speech", False):
                continue
            wanted.add(camera_id)
            if camera_id not in self._captures:
                blocks: queue.Queue = queue.Queue(maxsize=200)
                # Берём ОСНОВНОЙ путь камеры: он есть у всех камер go2rtc.
                # Путь <id>_audio создаёт сервис аудио только когда у камеры
                # включено перекодирование для браузера — на остальных его
                # нет, ffmpeg молча падал, и речь не распознавалась никогда
                # (проверено 01.01.2027: флаг detect_speech включён, фраз
                # ноль, в журнале только класс «Речь» от YAMNet).
                url = f"rtsp://{self.go2rtc_host}/{camera_id}"
                capture = AudioCapture(url, blocks=blocks)
                capture.start()
                self._captures[camera_id] = capture
                self._queues[camera_id] = blocks
                self._segmenters[camera_id] = SpeechSegmenter(
                    threshold_db=self.threshold_db)
                self._recent[camera_id] = deque(maxlen=8)
                logger.info(f"[{camera_id[:8]}] распознавание речи включено")

        for camera_id in list(self._captures):
            if camera_id not in wanted:
                self._captures.pop(camera_id).stop()
                self._queues.pop(camera_id, None)
                self._segmenters.pop(camera_id, None)
                self._recent.pop(camera_id, None)
                logger.info(f"[{camera_id[:8]}] распознавание речи выключено")

    async def _drain(self, camera_id: str) -> None:
        q = self._queues.get(camera_id)
        seg = self._segmenters.get(camera_id)
        if q is None or seg is None:
            return
        blocks = []
        while True:
            try:
                blocks.append(q.get_nowait())
            except queue.Empty:
                break
        if not blocks:
            return
        samples = np.concatenate(blocks)
        phrases = seg.feed(samples, now=time.time())
        for phrase in phrases:
            await self._handle_phrase(camera_id, phrase)

    async def _handle_phrase(self, camera_id: str, phrase: dict) -> None:
        if not self.recognizer.available:
            # Модель ещё грузится: фразу не копим — она уже неактуальна.
            if not self._waiting_logged:
                self._waiting_logged = True
                logger.info("речь: модель ещё не готова, фразы пропускаются")
            return

        try:
            res = await asyncio.to_thread(
                self.recognizer.transcribe_pcm, phrase["samples"],
                self.language or None)
        except Exception as e:
            logger.debug(f"[{camera_id[:8]}] речь не распознана: {e}")
            return

        text = (res.get("text") or "").strip()
        # Односимвольный «текст» — почти всегда щелчок или обрывок слова:
        # событие по нему в журнале только мешает.
        if len(text) < 2:
            return

        now = float(phrase.get("ended_at") or time.time())
        recent = self._recent.get(camera_id)
        if recent is None:
            recent = deque(maxlen=8)
            self._recent[camera_id] = recent
        for prev_text, prev_at in recent:
            if prev_text == text and now - prev_at < DEDUP_SECONDS:
                return
        recent.append((text, now))

        # Голосовой отпечаток — «кто сказал». Не посчитался (короткая
        # фраза, модель ещё грузится) — событие всё равно уходит: текст
        # важнее, а говорящего сервер просто не назовёт.
        embedding = None
        meta = {"model": self.recognizer.label}
        if self.embedder is not None and self.embedder.available:
            embedding = await asyncio.to_thread(self.embedder.embed,
                                                phrase["samples"])
            if embedding:
                meta["speaker_model"] = self.embedder.label

        payload = {
            "camera_id": camera_id,
            "timestamp": now,
            "text": text,
            "language": res.get("language") or self.language or "",
            "confidence": res.get("confidence", 0.0),
            "loudness_db": phrase.get("loudness_db", 0.0),
            "duration_sec": phrase.get("duration", 0.0),
            "metadata": meta,
        }
        if embedding:
            payload["speaker_embedding"] = embedding

        # Сам звук фразы — чтобы событие можно было прослушать в журнале.
        # WAV 16 кГц моно: фраза в пару секунд — десятки килобайт.
        try:
            wav = encode_wav(phrase["samples"])
            if wav:
                payload["audio_wav"] = base64.b64encode(wav).decode("ascii")
        except Exception as e:  # noqa: BLE001
            logger.debug(f"клип фразы не собран: {e}")
        try:
            await self.nc.publish(f"cameras.{camera_id}.speech",
                                  json.dumps(payload).encode())
        except Exception as e:
            logger.warning(f"не удалось опубликовать фразу: {e}")
            return

        logger.info(
            f"[{camera_id[:8]}] речь ({phrase.get('duration', 0):.1f} с, "
            f"{phrase.get('loudness_db', 0):.0f} дБ): {text}")
