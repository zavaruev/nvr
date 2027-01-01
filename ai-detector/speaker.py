"""Голосовые отпечатки: эмбеддинг говорящего по фразе.

Модель — CAM++ (3D-Speaker, вектор из 192 чисел) через sherpa-onnx: он сам
считает признаки (fbank) так, как ждёт модель, и не тащит второй рантайм —
onnxruntime уже в образе.

Зачем. Распознавание речи отвечает «что сказали», а отпечаток голоса —
«кто сказал»: у справочника голосов та же роль, что у справочника лиц.
Вектор сравнивается по косинусу, порог и включение — в настройках сервера.

Честно про качество: с камеры звук 8 кГц G.711, эхо и расстояние, а
запись чужого голоса неотличима от живого. Замер на синтезе (31.12.2026):
один голос, разные фразы — 0.57–0.80, разные голоса — 0.25–0.48, то есть
порог 0.5 разделяет не всегда. Поэтому голос — подсказка и условие
сценария, а не единственная проверка для двери.
"""

import logging
import os
import threading
import urllib.request

import numpy as np

logger = logging.getLogger("ai-detector.speaker")

SAMPLE_RATE = 16000

# CAM++ обучен на 16 кГц; окна короче 1 с дают неустойчивый вектор, поэтому
# короткие фразы не отпечатываем вовсе.
MIN_SECONDS = 1.0

def audio_metrics(samples) -> dict:
    """Метрики качества звука по float-сэмплам: длительность, пик, RMS и
    доля клиппинга.

    Зачем отдельно от вектора. Вектор сам по себе не говорит, годится ли
    запись в эталон: короткая, тихая или клиппованная запись всё равно
    даёт вектор, но шумный, и такой эталон потом мешает распознаванию.
    Решение по этим числам принимает backend, а здесь функция чистая —
    без модели и состояния, чтобы метрики считались одинаково и в
    тестах, и в боевом пути. Пустой вход даёт нули, а не падение:
    отсутствие звука — частный случай, а не ошибка вызывающего.
    """
    empty = {"duration_sec": 0.0, "peak": 0.0, "rms": 0.0, "clip_frac": 0.0}
    if samples is None:
        return empty
    data = np.asarray(samples, dtype=np.float32).ravel()
    if data.size == 0:
        return empty
    magnitude = np.abs(data)
    peak = float(magnitude.max())
    rms = float(np.sqrt(np.mean(magnitude.astype(np.float64) ** 2)))
    clip_frac = float(np.count_nonzero(magnitude >= 0.999) / data.size)
    return {
        "duration_sec": float(data.size / SAMPLE_RATE),
        "peak": peak,
        "rms": rms,
        "clip_frac": clip_frac,
    }


MODEL_URL = (
    "https://github.com/k2-fsa/sherpa-onnx/releases/download/"
    "speaker-recongition-models/"
    "3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx"
)


class SpeakerEmbedder:
    """Считает вектор говорящего по фразе (моно float32 16 кГц)."""

    def __init__(self, model_path: str = "", url: str = "", cache_dir: str = "/app/models/voice"):
        self.model_path = model_path or os.getenv("SPEAKER_MODEL_PATH", "")
        self.url = url or os.getenv("SPEAKER_MODEL_URL", MODEL_URL)
        self.cache_dir = cache_dir
        self._ext = None
        self._lock = threading.Lock()
        self._error: str | None = None

    @property
    def available(self) -> bool:
        return self._ext is not None

    @property
    def error(self) -> str | None:
        return self._error

    @property
    def label(self) -> str:
        """Имя модели: попадает в событие, чтобы векторы разных моделей не
        сравнивались между собой молча."""
        return "campplus"

    def load(self) -> bool:
        """Загружает модель (скачивая веса при необходимости)."""
        with self._lock:
            if self._ext is not None:
                return True
            try:
                import sherpa_onnx
            except Exception as e:  # noqa: BLE001 — причина важнее типа
                self._error = f"sherpa-onnx не установлен: {e}"
                logger.warning(f"голосовые отпечатки недоступны: {self._error}")
                return False

            path = self._ensure_model()
            if not path:
                return False
            try:
                cfg = sherpa_onnx.SpeakerEmbeddingExtractorConfig(
                    model=path, num_threads=1, debug=False, provider="cpu")
                ext = sherpa_onnx.SpeakerEmbeddingExtractor(cfg)
                # is_ready() у sherpa спрашивает поток, а не модель, поэтому
                # готовность проверяем по размерности вектора: ноль — модель
                # не поднялась.
                if ext.dim <= 0:
                    raise RuntimeError("модель не отдала размерность вектора")
                self._ext = ext
                logger.info(
                    f"голосовые отпечатки включены: {self.label}, "
                    f"вектор {ext.dim} чисел")
                return True
            except Exception as e:  # noqa: BLE001
                self._error = str(e)
                logger.warning(f"не удалось загрузить модель голоса: {e}")
                return False

    def embed(self, samples) -> list[float] | None:
        """Вектор говорящего или None, если не посчитать.

        Вектор нормируется к единице: тогда косинус — это скалярное
        произведение, и сравнение не зависит от громкости записи.
        """
        if self._ext is None or samples is None or len(samples) == 0:
            return None
        if len(samples) < int(SAMPLE_RATE * MIN_SECONDS):
            return None

        data = np.asarray(samples, dtype=np.float32)
        try:
            with self._lock:
                stream = self._ext.create_stream()
                stream.accept_waveform(SAMPLE_RATE, data)
                stream.input_finished()
                vec = np.array(self._ext.compute(stream), dtype=np.float32)
        except Exception as e:  # noqa: BLE001
            logger.debug(f"голосовой отпечаток не посчитан: {e}")
            return None

        if vec.size == 0:
            return None
        norm = float(np.linalg.norm(vec))
        if norm <= 0.0:
            return None
        return [float(v) for v in (vec / norm)]

    def _ensure_model(self) -> str | None:
        if self.model_path and os.path.exists(self.model_path):
            return self.model_path
        os.makedirs(self.cache_dir, exist_ok=True)
        path = os.path.join(self.cache_dir, "campplus.onnx")
        if os.path.exists(path) and os.path.getsize(path) > 1024 * 1024:
            return path
        logger.info("скачиваю модель голосовых отпечатков CAM++ (28 МБ)...")
        try:
            urllib.request.urlretrieve(self.url, path)
            logger.info(f"модель голоса сохранена: {path}")
            return path
        except Exception as e:  # noqa: BLE001
            self._error = f"не удалось скачать модель голоса: {e}"
            logger.warning(self._error)
            return None
