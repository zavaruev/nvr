"""Тесты голосовых отпечатков (без скачивания модели)."""

import numpy as np

import speaker


def test_embedder_is_unavailable_before_load():
    emb = speaker.SpeakerEmbedder(model_path="/nonexistent/x.onnx")
    assert emb.available is False
    assert emb.embed(np.zeros(16000, dtype=np.float32)) is None


def test_short_phrase_has_no_embedding():
    emb = speaker.SpeakerEmbedder(model_path="/nonexistent/x.onnx")
    # Даже если модель была бы загружена, фраза короче секунды — не повод
    # считать отпечаток: вектор получится неустойчивым.
    assert emb.embed(np.zeros(4000, dtype=np.float32)) is None


def test_embed_handles_empty_audio():
    emb = speaker.SpeakerEmbedder(model_path="/nonexistent/x.onnx")
    assert emb.embed(None) is None
    assert emb.embed(np.zeros(0, dtype=np.float32)) is None


def test_audio_metrics_known_values():
    # peak = max|x| = 1.0; клиппятся два сэмпла из пяти (|x| >= 0.999);
    # rms = sqrt((0 + 1 + 1 + 0.25 + 0.25) / 5) = sqrt(0.5).
    import math

    samples = np.array([0.0, 1.0, -1.0, 0.5, -0.5], dtype=np.float32)
    metrics = speaker.audio_metrics(samples)
    assert metrics["peak"] == 1.0
    assert metrics["clip_frac"] == 2 / 5
    assert math.isclose(metrics["rms"], math.sqrt(0.5), rel_tol=1e-6)
    assert math.isclose(metrics["duration_sec"], 5 / 16000, rel_tol=1e-9)


def test_audio_metrics_empty_is_zero():
    metrics = speaker.audio_metrics(np.zeros(0, dtype=np.float32))
    assert metrics == {
        "duration_sec": 0.0, "peak": 0.0, "rms": 0.0, "clip_frac": 0.0}


if __name__ == "__main__":
    test_embedder_is_unavailable_before_load()
    test_short_phrase_has_no_embedding()
    test_embed_handles_empty_audio()
    test_audio_metrics_known_values()
    test_audio_metrics_empty_is_zero()
    print("speaker tests OK")
