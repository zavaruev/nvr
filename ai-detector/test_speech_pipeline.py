"""Тесты речевого конвейера: сегментация фраз и сборка события."""

import asyncio

import numpy as np

import speech_pipeline as sp

SR = sp.SAMPLE_RATE


def _loud(sec, amp=0.2):
    return np.full(int(SR * sec), amp, dtype=np.float32)


def _silence(sec):
    return np.zeros(int(SR * sec), dtype=np.float32)


def _feed(seg, samples, block_sec=0.25, now=1000.0):
    """Подаёт звук блоками по 0.25 с, как это делает захват с камеры."""
    out = []
    step = int(SR * block_sec)
    for i in range(0, len(samples), step):
        out.extend(seg.feed(samples[i:i + step], now=now))
    return out


def test_silence_produces_no_phrases():
    seg = sp.SpeechSegmenter()
    assert _feed(seg, _silence(5.0)) == []


def test_single_phrase_is_closed_by_pause():
    seg = sp.SpeechSegmenter()
    phrases = _feed(seg, np.concatenate([_loud(1.5), _silence(2.0)]))
    assert len(phrases) == 1
    p = phrases[0]
    # К фразе добавляется запас перед началом речи (pre-roll) и её начало
    # не теряется: длительность близка к произнесённому.
    assert 1.3 <= p["duration"] <= 2.2
    assert p["loudness_db"] > -20
    assert p["ended_at"] == 1000.0
    assert len(p["samples"]) > int(SR * 1.0)


def test_click_is_not_a_phrase():
    # Короткий хлопок (200 мс) речью не считается.
    seg = sp.SpeechSegmenter()
    assert _feed(seg, np.concatenate([_loud(0.2), _silence(2.0)])) == []


def test_two_phrases_separated_by_pause():
    seg = sp.SpeechSegmenter()
    sound = np.concatenate([
        _loud(1.0), _silence(1.5), _loud(1.0), _silence(1.5),
    ])
    phrases = _feed(seg, sound)
    assert len(phrases) == 2


def test_long_speech_is_split():
    # Без предела длинный монолог копился бы бесконечно.
    seg = sp.SpeechSegmenter()
    phrases = _feed(seg, np.concatenate([_loud(15.0), _silence(1.5)]))
    assert len(phrases) >= 2
    for p in phrases:
        assert p["duration"] <= 13.0


def test_flush_returns_unfinished_phrase():
    seg = sp.SpeechSegmenter()
    # Речь идёт, паузы ещё не было.
    assert _feed(seg, _loud(1.0)) == []
    flushed = seg.flush()
    assert len(flushed) == 1
    assert flushed[0]["duration"] >= 0.9


class _FakeRecognizer:
    available = True
    label = "fake-whisper"

    def __init__(self, text="открой калитку"):
        self.text = text
        self.calls = 0

    def transcribe_pcm(self, samples, language=None):
        self.calls += 1
        return {"text": self.text, "language": "ru", "confidence": 0.9,
                "duration": round(len(samples) / float(SR), 2)}


class _FakeNats:
    def __init__(self):
        self.published = []

    async def publish(self, subject, payload):
        self.published.append((subject, payload))


def _phrase(duration=1.5):
    return {
        "samples": _loud(duration),
        "duration": duration,
        "loudness_db": -14.0,
        "ended_at": 1000.0,
    }


def test_phrase_published_as_speech_event():
    nc = _FakeNats()
    rec = _FakeRecognizer()
    pipe = sp.SpeechPipeline(nc, None, rec, go2rtc_host="host:8554")
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))

    assert rec.calls == 1
    assert len(nc.published) == 1
    subject, payload = nc.published[0]
    assert subject == "cameras.cam-1.speech"
    import json
    ev = json.loads(payload)
    assert ev["camera_id"] == "cam-1"
    assert ev["text"] == "открой калитку"
    assert ev["language"] == "ru"
    assert ev["confidence"] == 0.9
    assert ev["duration_sec"] == 1.5
    assert ev["metadata"]["model"] == "fake-whisper"


def test_same_text_is_not_published_twice():
    nc = _FakeNats()
    pipe = sp.SpeechPipeline(nc, None, _FakeRecognizer(), go2rtc_host="host:8554")
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    assert len(nc.published) == 1


def test_short_garbage_is_dropped():
    nc = _FakeNats()
    pipe = sp.SpeechPipeline(nc, None, _FakeRecognizer(text="а"), go2rtc_host="host:8554")
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    assert nc.published == []


def test_phrase_is_skipped_while_model_loads():
    nc = _FakeNats()
    rec = _FakeRecognizer()
    rec.available = False
    pipe = sp.SpeechPipeline(nc, None, rec, go2rtc_host="host:8554")
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    assert rec.calls == 0
    assert nc.published == []


def test_steady_noise_does_not_trigger():
    # Шумовой фон домофона (~-40 дБ, медиана -48 с выбросами до -37): жёсткий
    # порог -45 дБ разбирал бы его как речь без остановки. Порог обязан
    # подниматься над фоном сам.
    seg = sp.SpeechSegmenter()
    rng = np.random.default_rng(1)
    noise = rng.normal(0, 0.01, size=int(SR * 12)).astype(np.float32)
    assert _feed(seg, noise) == []


def test_speech_louder_than_noise_is_detected():
    seg = sp.SpeechSegmenter()
    rng = np.random.default_rng(2)
    noise = rng.normal(0, 0.005, size=int(SR * 3)).astype(np.float32)
    tail = rng.normal(0, 0.005, size=int(SR * 2)).astype(np.float32)
    sound = np.concatenate([noise, _loud(1.5, amp=0.2), tail])
    phrases = _feed(seg, sound)
    assert len(phrases) == 1
    assert phrases[0]["loudness_db"] > -30


class _FakeEmbedder:
    available = True
    label = "fake-voice"

    def __init__(self):
        self.calls = 0

    def embed(self, samples):
        self.calls += 1
        return [0.1, 0.2, 0.3]


def test_phrase_carries_speaker_embedding():
    import json
    nc = _FakeNats()
    emb = _FakeEmbedder()
    pipe = sp.SpeechPipeline(nc, None, _FakeRecognizer(), go2rtc_host="host:8554",
                             embedder=emb)
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    assert emb.calls == 1
    ev = json.loads(nc.published[0][1])
    assert ev["speaker_embedding"] == [0.1, 0.2, 0.3]
    assert ev["metadata"]["speaker_model"] == "fake-voice"


def test_phrase_without_embedder_has_no_speaker_vector():
    import json
    nc = _FakeNats()
    pipe = sp.SpeechPipeline(nc, None, _FakeRecognizer(), go2rtc_host="host:8554",
                             embedder=None)
    asyncio.run(pipe._handle_phrase("cam-1", _phrase()))
    ev = json.loads(nc.published[0][1])
    assert "speaker_embedding" not in ev


def test_phrase_carries_audio_clip():
    # Звук фразы едет вместе с событием (WAV 16 кГц моно) — чтобы событие
    # можно было прослушать в журнале.
    import base64
    import json
    nc = _FakeNats()
    pipe = sp.SpeechPipeline(nc, None, _FakeRecognizer(), go2rtc_host="host:8554",
                             embedder=None)
    asyncio.run(pipe._handle_phrase("cam-1", _phrase(duration=1.5)))
    ev = json.loads(nc.published[0][1])
    wav = base64.b64decode(ev["audio_wav"])
    assert wav[:4] == b"RIFF"
    # 44 байта заголовка + 1.5 с × 16000 × 2 байта
    assert len(wav) == 44 + int(1.5 * 16000) * 2
