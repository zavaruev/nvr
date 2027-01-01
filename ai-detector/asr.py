"""Распознавание речи из голосовых сообщений (faster-whisper).

Зачем отдельный модуль. Голосовое сообщение из Telegram — это OGG/Opus,
а модели нужен поток чисел. Декодирование делает ffmpeg: он уже есть
в образе (им же забирается звук камер), стабильно понимает opus, ogg,
mp3, m4a и не тянет в зависимости ещё одну библиотеку.

Модель загружается лениво и в отдельном потоке: первый старт читает веса
с диска (сотни мегабайт), и держать на этом цикл кадров нельзя. Пока
модель не готова, запрос честно отвечает «ещё не готово» — бот скажет
об этом человеку, а не будет молчать минуту.
"""

import logging
import os
import subprocess
import threading

import numpy as np

logger = logging.getLogger("ai-detector.asr")

# Частота, на которой работает Whisper. Приводим звук к ней в ffmpeg:
# ресемплинг силами ffmpeg дешевле и точнее, чем numpy-интерполяция.
SAMPLE_RATE = 16000

# Предел длительности голосового, сек. В Telegram голосовое может быть
# до часа, но в нашем случае это вопрос оператора о происходящем: минута
# с запасом покрывает осмысленную фразу, а всё дольше — уже не запрос.
MAX_SECONDS = float(os.getenv("ASR_MAX_SECONDS", "180"))


class SpeechRecognizer:
    """Распознаёт речь и отдаёт текст на русском (или заданном языке)."""

    def __init__(
        self,
        model_name: str = "small",
        device: str = "auto",
        compute_type: str = "auto",
        language: str = "ru",
        cache_dir: str = "/app/models/whisper",
        cpu_threads: int = 0,
    ):
        self.model_name = model_name
        self.device = device
        self.compute_type = compute_type
        # Пустая строка означает «определять язык автоматически». Для
        # русского сервера язык задан явно: на короткой фразе автоопределение
        # ошибается и переводит распознавание на английский.
        self.language = language or None
        self.cache_dir = cache_dir
        self.cpu_threads = cpu_threads

        self._model = None
        self._error: str | None = None
        self._lock = threading.Lock()
        self._loaded = threading.Event()

    # --- состояние ---

    @property
    def available(self) -> bool:
        """Готова ли модель принимать запросы."""
        return self._model is not None

    @property
    def error(self) -> str | None:
        return self._error

    @property
    def label(self) -> str:
        """Имя модели для журнала и ответа: по нему видно, что посчитало."""
        return f"faster-whisper:{self.model_name}"

    def load(self) -> bool:
        """Загружает модель. Повторный вызов ничего не делает."""
        with self._lock:
            if self._model is not None or self._error is not None:
                return self._model is not None
            try:
                from faster_whisper import WhisperModel
            except Exception as e:  # noqa: BLE001 — причина важнее типа
                self._error = f"faster-whisper не установлен: {e}"
                logger.warning(self._error)
                self._loaded.set()
                return False

            attempts = self._attempts()
            for device, compute_type in attempts:
                try:
                    os.makedirs(self.cache_dir, exist_ok=True)
                    logger.info(
                        "загрузка модели распознавания речи %s (%s, %s)",
                        self.model_name, device, compute_type,
                    )
                    self._model = WhisperModel(
                        self.model_name,
                        device=device,
                        compute_type=compute_type,
                        download_root=self.cache_dir,
                        cpu_threads=self.cpu_threads,
                    )
                    self.device = device
                    self.compute_type = compute_type
                    logger.info(
                        "распознавание речи готово: %s, %s/%s",
                        self.model_name, device, compute_type,
                    )
                    self._loaded.set()
                    return True
                except Exception as e:  # noqa: BLE001
                    self._error = str(e)
                    logger.warning(
                        "не удалось загрузить модель на %s/%s: %s",
                        device, compute_type, e,
                    )

            self._loaded.set()
            return False

    def _attempts(self) -> list[tuple[str, str]]:
        """Порядок попыток запуска модели.

        На машине с видеокартой первый вариант — CUDA: распознавание
        минутной фразы там занимает секунды вместо десятков секунд.
        Если CUDA-сборка ctranslate2 не поднялась (нет cuBLAS нужной
        версии), откатываемся на процессор — это лучше, чем не работать.
        """
        device = (self.device or "auto").lower()
        compute = (self.compute_type or "auto").lower()

        if device == "auto":
            device = "cuda" if _cuda_available() else "cpu"
        if compute == "auto":
            compute = _pick_compute(device)

        attempts = [(device, compute)]
        if device == "cuda":
            attempts.append(("cpu", _pick_compute("cpu")))
        return attempts

    def wait_ready(self, timeout: float | None = None) -> bool:
        """Ждёт загрузку модели, но не дольше timeout."""
        self._loaded.wait(timeout)
        return self.available

    # --- распознавание ---

    def transcribe(self, audio: bytes, language: str | None = None) -> dict:
        """Декодирует звук и возвращает текст.

        audio — исходные байты файла (ogg/opus/mp3/wav). Исключение
        выбрасывается только если звук не декодировался вовсе: пустой
        результат — это «речи не разобрал», и бот должен ответить
        по-человечески, а не ошибкой.
        """
        if not self.available:
            raise RuntimeError("модель распознавания речи не загружена")

        samples, duration = decode_to_pcm(audio)
        if samples.size == 0 or duration <= 0:
            raise ValueError("в записи нет звука")

        result = self.transcribe_pcm(samples, language)
        result["duration"] = round(float(duration), 2)
        return result

    def transcribe_pcm(self, samples, language: str | None = None) -> dict:
        """Распознаёт речь из готовых сэмплов (моно float32 16 кГц).

        Отдельно от transcribe: звук с камеры приходит потоком PCM, и
        заворачивать фразу в OGG ради того, чтобы ffmpeg тут же разобрал её
        обратно, — лишняя работа на каждой фразе.

        Confidence — единица минус средняя вероятность «это не речь»
        (no_speech_prob у Whisper). Это оценка «модель уверена, что тут
        говорят», а не «процент правильности текста»: точности распознавания
        Whisper числом не отдаёт.
        """
        if not self.available:
            raise RuntimeError("модель распознавания речи не загружена")

        if samples is None or len(samples) == 0:
            raise ValueError("в записи нет звука")
        samples = np.asarray(samples, dtype=np.float32)
        duration = samples.size / float(SAMPLE_RATE)

        lang = language or self.language
        segments, info = self._model.transcribe(
            samples,
            language=lang,
            # VAD отсекает паузы и щелчки: без него модель на тишине
            # выдаёт «Спасибо за просмотр» — заученную фразу из обучающих
            # субтитров.
            vad_filter=True,
            vad_parameters={"min_silence_duration_ms": 400},
            # Детерминированное распознавание: один и тот же вопрос должен
            # давать одну и ту же команду.
            beam_size=1,
            condition_on_previous_text=False,
        )

        parts: list[str] = []
        no_speech: list[float] = []
        for seg in segments:
            text = (seg.text or "").strip()
            if text:
                parts.append(text)
            p = getattr(seg, "no_speech_prob", None)
            if p is not None:
                no_speech.append(float(p))

        confidence = 0.0
        if no_speech:
            confidence = max(0.0, min(1.0, 1.0 - sum(no_speech) / len(no_speech)))

        return {
            "text": " ".join(parts).strip(),
            "language": getattr(info, "language", lang) or lang or "",
            "duration": round(float(duration), 2),
            "confidence": round(confidence, 3),
        }


def _pick_compute(device: str) -> str:
    """Выбирает тип вычислений, который поддерживает эта сборка.

    Спрашиваем ctranslate2, а не берём «float16 на видеокарте» наугад:
    на старых картах (P100, compute capability 6.0) float16 не
    поддерживается, и модель молча падала на процессор. Замер 06.12.2026:
    на P100 ctranslate2 4.9.2 отдаёт для cuda только float32 — на нём
    распознавание идёт на видеокарте и всё равно в разы быстрее, чем
    int8 на процессоре.
    """
    try:
        import ctranslate2

        supported = ctranslate2.get_supported_compute_types(device)
    except Exception:  # noqa: BLE001
        # Список получить не удалось (например, в контейнере нет драйвера
        # CUDA при проверке). Берём безопасный вариант: float32 на
        # видеокарте поддерживают все версии, int8 — обычный выбор для
        # процессора. Гадать про float16 здесь нельзя: именно из-за него
        # модель молча падала на процессор.
        return "float32" if device == "cuda" else "int8"

    order = ("float16", "int8_float16", "float32") if device == "cuda" \
        else ("int8", "int8_float32", "float32", "int16")
    for candidate in order:
        if candidate in supported:
            return candidate
    return "float32"


def _cuda_available() -> bool:
    """Есть ли видеокарта, пригодная для ctranslate2.

    Проверяем через torch, а не через ctranslate2: torch уже в образе и
    его ответ совпадает с тем, что видит детекция.
    """
    try:
        import torch

        return bool(torch.cuda.is_available())
    except Exception:  # noqa: BLE001
        return False


def decode_to_pcm(audio: bytes) -> tuple[np.ndarray, float]:
    """Приводит любой звуковой файл к моно float32 16 кГц.

    Возвращает (сэмплы, длительность в секундах). ffmpeg читает из stdin
    и пишет в stdout: промежуточный файл на диске не нужен, а голосовое
    в Telegram небольшое.
    """
    if not audio:
        return np.zeros(0, dtype=np.float32), 0.0

    cmd = [
        "ffmpeg", "-v", "error",
        "-i", "pipe:0",
        "-vn",
        "-ac", "1",
        "-ar", str(SAMPLE_RATE),
        "-f", "s16le",
        "-acodec", "pcm_s16le",
        # Ограничение длительности на стороне декодера: не тратим память
        # на часовую запись, которую всё равно не будем распознавать.
        "-t", str(MAX_SECONDS),
        "pipe:1",
    ]
    try:
        proc = subprocess.run(
            cmd, input=audio, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            timeout=120,
        )
    except subprocess.TimeoutExpired as e:
        raise ValueError("не удалось декодировать звук: превышено время") from e

    if proc.returncode != 0:
        detail = (proc.stderr or b"").decode("utf-8", "ignore").strip()
        raise ValueError(f"не удалось декодировать звук: {detail[:200]}")
    if not proc.stdout:
        return np.zeros(0, dtype=np.float32), 0.0

    samples = np.frombuffer(proc.stdout, dtype=np.int16).astype(np.float32)
    samples /= 32768.0
    duration = samples.size / float(SAMPLE_RATE)
    return samples, duration
