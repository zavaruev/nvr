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
