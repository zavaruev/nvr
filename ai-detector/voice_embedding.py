"""Голосовой эмбеддинг картотеки: CAMPPlus прямо в детекторе.

Зачем здесь, а не отдельным сервисом speaker-id: NVR -- единая база картотеки,
и вектор голоса нужен в двух местах одного контура -- при приёме сэмплов через
API и при непрерывной идентификации речи в аудио-конвейере. Отдельный
HTTP-сервис на каждый 1,5-секундный фрагмент добавил бы сетевой хоп и второй
экземпляр модели на той же видеокарте.

Конвейер повторяет speaker-id до бита, иначе уже записанные голоса
(speakers/*.npy) перестали бы совпадать с новыми векторами:
16 кГц моно -> пиковая нормализация 0.9 -> Kaldi fbank 80 мел-каналов
(окно 25 мс, шаг 10 мс, dither=0) -> вычитание среднего по времени ->
CAMPPlus (TSTP-пулинг) -> L2-нормализация.

Почему пиковая нормализация: браузерный Opus приходит тихим (~0.22), а
эталонные записи -- громкими (~0.99). Без неё косинус падал с 0.97 до ~0.26,
то есть человек переставал узнаваться.
"""

import io
import logging
import os
import threading

import numpy as np

logger = logging.getLogger("ai-detector.voice")

# Частота, на которой обучен CAMPPlus и посчитаны все существующие галереи.
SAMPLE_RATE = 16000
# Размерность эмбеддинга CAMPPlus: смена означает несовместимость со старыми
# галереями, поэтому она зафиксирована.
EMBED_DIM = 512


def voice_registry_enabled() -> bool:
    """Глобальный выключатель голосовой надстройки (общий с backend).

    Читается из той же VOICE_REGISTRY_ENABLED, что и в Go: одна переменная
    в .env управляет обеими половинами контура. Пусто = выключено (поведение
    апстрима): модель не грузится, а речь попадает в журнал без подписи.
    """
    return os.getenv("VOICE_REGISTRY_ENABLED", "").strip().lower() in (
        "1", "true", "yes", "on"
    )


def _resolve_torch_device(requested: str) -> str:
    """'auto' | 'cpu' | 'cuda'/'0' -> имя устройства torch.

    Отсутствие CUDA не ошибка: на процессоре модель маленькая и работает,
    а установка без видеокарты не должна падать из-за голоса.
    """
    import torch

    want = (requested or "auto").strip().lower()
    cuda = torch.cuda.is_available()
    if want in ("", "auto"):
        return "cuda:0" if cuda else "cpu"
    if want in ("cuda", "gpu", "0"):
        if cuda:
            return "cuda:0"
        logger.warning("голосовая модель: CUDA просили, но её нет -- считаем на процессоре")
        return "cpu"
    return "cpu"


class VoiceEmbedder:
    """CAMPPlus: звук -> L2-нормализованный вектор 512.

    Загрузка ленивая и в фоне (как у ASR/TTS): чтение весов с диска не должно
    задерживать приём кадров. До готовности `available` = False, а вызывающий
    получает честную ошибку, а не пустой вектор.
    """

    def __init__(self, model_path: str = "", device: str = ""):
        self.model_path = model_path or os.getenv(
            "VOICE_MODEL_PATH", "/app/models/speaker_id/campplus_avg_model.pt"
        )
        self.device_pref = device or os.getenv("VOICE_DEVICE", "auto")
        self.model = None
        self.device = "cpu"
        self.error = ""
        self._loaded = False
        # Инференс сериализуется: CUDA-контекст и BatchNorm-состояние модели
        # не рассчитаны на одновременный вызов из нескольких потоков.
        self._lock = threading.Lock()

    @property
    def available(self) -> bool:
        return self._loaded

    def load(self) -> None:
        """Читает чекпойнт и прогревает модель. Ошибка не бросается наружу."""
        with self._lock:
            if self._loaded:
                return
            try:
                import torch

                from campplus_model import CAMPPlus

                self.device = _resolve_torch_device(self.device_pref)
                model = CAMPPlus(feat_dim=80, embed_dim=EMBED_DIM, pooling_func="TSTP")
                ckpt = torch.load(
                    self.model_path, map_location=self.device, weights_only=True
                )
                # Чекпойнт сохранён из DataParallel: убираем 'module.' и
                # отбрасываем классификационную голову -- нужен только
                # эмбеддинг-бэкбон.
                state = {}
                for key, value in ckpt.items():
                    key = key.replace("module.", "")
                    if not key.startswith("projection"):
                        state[key] = value
                model.load_state_dict(state)
                model.eval().to(self.device)
                with torch.no_grad():
                    model(torch.randn(1, 100, 80, device=self.device))
                self.model = model
                self._loaded = True
                logger.info(f"голосовая модель загружена: {self.model_path} ({self.device})")
            except Exception as e:  # файла нет, torchaudio нет, битый чекпойнт
                self.error = str(e)
                logger.warning(f"голосовая модель недоступна: {e}")

    def _fbank(self, signal, fs: int):
        """Волна -> вход CAMPPlus: 80-мерные log-mel признаки Kaldi."""
        import torchaudio
        import torchaudio.compliance.kaldi as kaldi

        if fs != SAMPLE_RATE:
            signal = torchaudio.functional.resample(signal, fs, SAMPLE_RATE)
        # Kaldi ждёт двумерный тензор (канал, сэмплы): одномерный он
        # индексирует как канал и падает. У нас всегда один канал.
        if signal.dim() == 1:
            signal = signal.unsqueeze(0)
        fbank = kaldi.fbank(
            signal,
            num_mel_bins=80,
            frame_length=25,
            frame_shift=10,
            # dither=0 обязателен: сигнал у нас float [-1,1], и стандартный
            # гауссов шум Kaldi (рассчитанный на int16) делал эмбеддинги
            # недетерминированными.
            dither=0.0,
            sample_frequency=SAMPLE_RATE,
        )
        # Среднее по времени убирает постоянную составляющую канала записи.
        fbank = fbank - fbank.mean(dim=0, keepdim=True)
        return fbank.unsqueeze(0)

    def embed_waveform(self, signal, fs: int) -> np.ndarray:
        """Волна float [-1,1] на `fs` -> нормализованный эмбеддинг 512."""
        import torch
        import torch.nn.functional as F

        if not self._loaded or self.model is None:
            raise RuntimeError(self.error or "голосовая модель не загружена")
        if signal.numel() == 0:
            raise ValueError("пустой звук")
        peak = signal.abs().max()
        if peak > 0:
            signal = signal / peak * 0.9
        fbank = self._fbank(signal.to(torch.float32), fs).to(self.device)
        with self._lock, torch.no_grad():
            emb = self.model(fbank)
        emb = F.normalize(emb, p=2, dim=-1)
        return emb.squeeze(0).detach().cpu().numpy().astype(np.float32)

    def embed_pcm16(self, pcm, fs: int = SAMPLE_RATE) -> np.ndarray:
        """Сырой PCM s16le -> эмбеддинг. Основной путь для аудио-конвейера."""
        import torch

        arr = (
            np.frombuffer(pcm, dtype=np.int16)
            if isinstance(pcm, (bytes, bytearray))
            else np.asarray(pcm, dtype=np.int16)
        )
        signal = torch.from_numpy(arr.astype(np.float32) / 32768.0)
        return self.embed_waveform(signal, fs)


def decode_audio(raw: bytes):
    """Любой контейнер (Ogg/Opus, WAV, WebM, MP3) -> (int16 PCM, 16 кГц).

    Через PyAV, а не подпроцесс ffmpeg: av уже стоит в образе для работы с
    кадрами, декодирование идёт в памяти и не требует временных файлов.
    Результат -- моно 16 кГц s16le, ровно то, что ждёт embed_pcm16.
    """
    import av

    if not raw:
        raise ValueError("пустой звук")
    chunks = []
    with av.open(io.BytesIO(raw)) as container:
        stream = next((s for s in container.streams if s.type == "audio"), None)
        if stream is None:
            raise ValueError("в файле нет звуковой дорожки")
        resampler = av.AudioResampler(format="s16", layout="mono", rate=SAMPLE_RATE)
        for frame in container.decode(stream):
            for out in resampler.resample(frame) or []:
                chunks.append(out.to_ndarray().reshape(-1))
        for out in resampler.resample(None) or []:
            chunks.append(out.to_ndarray().reshape(-1))
    if not chunks:
        raise ValueError("не удалось декодировать звук")
    return np.concatenate(chunks).astype(np.int16), SAMPLE_RATE
