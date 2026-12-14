"""Синтез речи: ответ системы голосом.

Зачем в детекторе. TTS на видеокарте считается за доли секунды, а рядом
уже лежат torch и кэш моделей — то же место, где живёт распознавание речи.
Бэкенду остаётся отправить текст и получить готовый OGG/Opus.

Модель — Silero (русские голоса aidar, baya, kseniya, xenia, eugene).
Она работает офлайн: в закрытой сети установка не должна зависеть от
внешнего сервиса озвучки. Веса качаются один раз в кэш torch.
"""

import logging
import os
import subprocess
import threading
import wave
from io import BytesIO

import numpy as np

logger = logging.getLogger("ai-detector.tts")

# Предел текста для озвучки. Ответ бота — два-четыре предложения; всё
# длиннее в голосе слушать неудобно, и такое лучше отправить текстом.
MAX_CHARS = int(os.getenv("TTS_MAX_CHARS", "600"))


class SpeechSynthesizer:
    """Голос Silero: текст → OGG/Opus."""

    def __init__(
        self,
        language: str = "ru",
        speaker: str = "v4_ru",
        voice: str = "aidar",
        sample_rate: int = 48000,
        cache_dir: str = "/app/models/torch",
    ):
        self.language = language
        self.speaker = speaker
        self.voice = voice or "aidar"
        self.sample_rate = sample_rate
        self.cache_dir = cache_dir

        self._model = None
        self._error: str | None = None
        self._lock = threading.Lock()
        self._loaded = threading.Event()

    @property
    def available(self) -> bool:
        return self._model is not None

    @property
    def error(self) -> str | None:
        return self._error

    @property
    def label(self) -> str:
        return f"silero:{self.speaker}/{self.voice}"

    def load(self) -> bool:
        """Загружает модель в отдельном потоке при старте."""
        with self._lock:
            if self._model is not None or self._error is not None:
                return self._model is not None
            try:
                import torch

                # Кэш моделей: том, иначе веса качаются после каждой
                # пересборки образа.
                os.environ.setdefault("TORCH_HOME", self.cache_dir)
                os.makedirs(self.cache_dir, exist_ok=True)

                logger.info("загрузка голоса %s (%s)", self.voice, self.speaker)
                model, _ = torch.hub.load(
                    "snakers4/silero-models",
                    "silero_tts",
                    language=self.language,
                    speaker=self.speaker,
                    trust_repo=True,
                )
                self._model = model
                # Прогрев: первый синтез собирает графы torch и занимает
                # секунды. Лучше потратить их на старте, чем заставлять
                # первого спросившего ждать ответа.
                try:
                    model.apply_tts(text="проверка", speaker=self.voice,
                                    sample_rate=self.sample_rate)
                except Exception as e:  # noqa: BLE001
                    logger.debug("прогрев синтеза не удался: %s", e)

                logger.info("синтез речи готов: %s", self.label)
                self._loaded.set()
                return True
            except Exception as e:  # noqa: BLE001 — причина важнее типа
                self._error = str(e)
                logger.warning("синтез речи недоступен: %s", e)
                self._loaded.set()
                return False

    def wait_ready(self, timeout: float | None = None) -> bool:
        self._loaded.wait(timeout)
        return self.available

    def synthesize(self, text: str, voice: str | None = None) -> tuple[bytes, float]:
        """Озвучивает текст и возвращает OGG/Opus и длительность в секундах.

        Пустой текст — пустой результат: это не ошибка, бот просто не
        станет отправлять голосовое.
        """
        text = (text or "").strip()
        if not text:
            return b"", 0.0
        if not self.available:
            raise RuntimeError("синтез речи не загружен")
        if len(text) > MAX_CHARS:
            raise ValueError(
                f"текст длиннее {MAX_CHARS} символов — озвучивать его не стоит")

        # Разметку из ответа убираем: в речи «<b>» читается как мусор.
        clean = strip_markup(text)

        with self._lock:
            try:
                audio = self._model.apply_tts(
                    text=clean,
                    speaker=voice or self.voice,
                    sample_rate=self.sample_rate,
                )
            except ValueError as e:
                # Сама модель бросает ValueError() без текста, когда текст
                # не подходит языку модели: в журнале остаётся пустая
                # причина, и оператор ищет её в камере вместо текста фразы.
                # Проверено на стенде: английская фраза на v4_ru даёт
                # ровно такой пустой ValueError.
                raise ValueError(
                    "модель синтеза отказалась от текста (нет русских букв "
                    "или незнакомый голос): " + (str(e) or "без пояснения")
                ) from e

        samples = audio.detach().cpu().numpy()
        samples = np.clip(samples, -1.0, 1.0)
        pcm = (samples * 32767).astype(np.int16)
        if len(pcm) == 0:
            # Русская модель на тексте не русскими буквами (английский
            # пресет из интерфейса) возвращает пустой тензор без ошибки.
            # Молчаливый пустой «успех» у вызывающего выглядит как
            # принятая фраза, которой камера так и не сказала, — причину
            # видно только в журнале синтеза. Ошибка обязана быть громкой.
            raise ValueError(
                "синтез вернул пустой звук (текст, вероятно, не на русском языке)")

        ogg = encode_ogg_opus(pcm, self.sample_rate)
        duration = len(pcm) / float(self.sample_rate)
        return ogg, duration


def strip_markup(text: str) -> str:
    """Убирает HTML-теги и значки списка: их не должно быть в речи."""
    out = []
    depth = 0
    for ch in text:
        if ch == "<":
            depth += 1
            continue
        if ch == ">":
            depth = max(0, depth - 1)
            continue
        if depth == 0:
            out.append(ch)
    result = "".join(out).replace("•", ",").replace("*", "")
    # Двойные запятые и пробелы после чистки выглядят как паузы-заикания.
    while "  " in result:
        result = result.replace("  ", " ")
    while ",," in result:
        result = result.replace(",,", ",")
    return result.strip()


def encode_ogg_opus(pcm: np.ndarray, sample_rate: int) -> bytes:
    """Собирает OGG/Opus из сырых сэмплов.

    Сначала WAV в памяти, потом ffmpeg: он уже в образе (им же
    декодируется звук голосовых), и libopus доступен в его сборке.
    """
    wav = BytesIO()
    with wave.open(wav, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(sample_rate)
        w.writeframes(pcm.tobytes())

    cmd = [
        "ffmpeg", "-v", "error",
        "-f", "wav", "-i", "pipe:0",
        "-c:a", "libopus",
        "-b:a", "48k",
        "-ar", "48000",
        "-ac", "1",
        "-f", "ogg",
        "pipe:1",
    ]
    proc = subprocess.run(
        cmd, input=wav.getvalue(), stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        timeout=120,
    )
    if proc.returncode != 0:
        detail = (proc.stderr or b"").decode("utf-8", "ignore").strip()
        raise ValueError(f"не удалось собрать OGG/Opus: {detail[:200]}")
    return proc.stdout
