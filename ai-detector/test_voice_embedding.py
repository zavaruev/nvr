"""Проверки голосового эмбеддинга: декодирование и честные отказы.

Запуск внутри образа детектора: там torch/torchaudio/PyAV.
Тест с настоящей моделью включается, только когда чекпойнт CAMPPlus
доступен по VOICE_MODEL_PATH -- без весов проверять нечего.
"""

import io
import os
import unittest
import wave

import numpy as np

from voice_embedding import (
    SAMPLE_RATE, VoiceEmbedder, decode_audio, voice_registry_enabled,
)


def wav_bytes(seconds: float = 0.5, rate: int = 16000, freq: float = 220.0) -> bytes:
    """Синтетический моно-WAV: синус без клиппинга."""
    t = np.arange(int(seconds * rate)) / rate
    samples = (np.sin(2 * np.pi * freq * t) * 8000).astype(np.int16)
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(samples.tobytes())
    return buf.getvalue()


class RegistrySwitchTest(unittest.TestCase):
    """Выключатель закрыт по умолчанию: без явного true -- поведение апстрима."""

    def setUp(self):
        self._saved = os.environ.pop("VOICE_REGISTRY_ENABLED", None)

    def tearDown(self):
        os.environ.pop("VOICE_REGISTRY_ENABLED", None)
        if self._saved is not None:
            os.environ["VOICE_REGISTRY_ENABLED"] = self._saved

    def test_default_is_off(self):
        self.assertFalse(voice_registry_enabled())

    def test_truthy_values_turn_it_on(self):
        for value in ("1", "true", "TRUE", "yes", "on"):
            os.environ["VOICE_REGISTRY_ENABLED"] = value
            self.assertTrue(voice_registry_enabled(), value)

    def test_other_values_leave_it_off(self):
        for value in ("0", "false", "no", "off", "disabled", ""):
            os.environ["VOICE_REGISTRY_ENABLED"] = value
            self.assertFalse(voice_registry_enabled(), value)


class DecodeAudioTest(unittest.TestCase):
    def test_wav_is_decoded_to_16k_mono_int16(self):
        pcm, fs = decode_audio(wav_bytes(0.5))
        self.assertEqual(fs, SAMPLE_RATE)
        self.assertEqual(pcm.dtype, np.int16)
        self.assertAlmostEqual(len(pcm) / fs, 0.5, places=1)

    def test_other_sample_rate_is_resampled(self):
        pcm, fs = decode_audio(wav_bytes(0.5, rate=8000))
        self.assertEqual(fs, SAMPLE_RATE)
        self.assertAlmostEqual(len(pcm) / fs, 0.5, places=1)

    def test_empty_audio_is_refused(self):
        with self.assertRaises(ValueError):
            decode_audio(b"")

    def test_garbage_is_refused(self):
        with self.assertRaises(Exception):
            decode_audio(b"not audio at all")


class VoiceEmbedderTest(unittest.TestCase):
    def test_embedding_before_load_is_an_error_not_an_empty_vector(self):
        # Пустой вектор неотличим от «человека нет в галерее» -- отказ
        # обязан быть исключением, иначе событие молча потеряет говорящего.
        e = VoiceEmbedder(model_path="/nonexistent-campplus.pt")
        with self.assertRaises(RuntimeError):
            e.embed_pcm16(np.zeros(16000, dtype=np.int16))

    def test_missing_checkpoint_is_reported_not_raised(self):
        e = VoiceEmbedder(model_path="/nonexistent-campplus.pt")
        e.load()  # не должен бросать: старт детектора не зависит от голоса
        self.assertFalse(e.available)
        self.assertNotEqual(e.error, "")

    @unittest.skipUnless(
        os.environ.get("VOICE_MODEL_PATH") and os.path.exists(os.environ["VOICE_MODEL_PATH"]),
        "нет чекпойнта CAMPPlus (VOICE_MODEL_PATH)",
    )
    def test_real_model_returns_normalized_deterministic_vector(self):
        e = VoiceEmbedder()
        e.load()
        self.assertTrue(e.available, e.error)
        pcm = np.frombuffer(wav_bytes(2.0), dtype=np.int16)[44:]
        a = e.embed_pcm16(pcm)
        b = e.embed_pcm16(pcm)
        self.assertEqual(len(a), 512)
        self.assertAlmostEqual(float(np.linalg.norm(a)), 1.0, places=4)
        self.assertGreater(float(np.dot(a, b)), 0.999)


if __name__ == "__main__":
    unittest.main()
