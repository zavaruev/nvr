#!/usr/bin/env python3
"""Синтез речи отдельным сервисом: OpenAI-совместимый POST /v1/audio/speech.

Зачем отдельный контейнер, а не модель внутри детектора. Встроенный в
детектор Silero v4_ru не умеет ударения/ё и перевод цифр словами, а на
тексте не русскими буквами молча отдавал пустой звук — вызывающий
видел «успех» и ничего не произносил. Здесь каждая ошибка — громкий
HTTP-ответ: неизвестный голос — 400 со списком доступных для языка,
пустой результат модели — 500, а не пустой файл.

Язык определяется по письменности текста, а не по голосу: кириллица —
русская Silero v5_6 (ударения, ё, омографы, цифры словами до синтеза),
латиница — английская Silero v3_en, хангыль и иероглифы — Piper-голоса
(у Silero таких моделей нет). Голос обязан принадлежать языку текста:
чужой голос получает 400, а не молчаливую подмену дефолтным.

Модели запечены в образ (см. models.json) и лежат в томе: при старте
updater раскладывает запечённые копии и проверяет обновления у
издателей; без сети сервис стартует на запечённых.
"""
import io
import logging
import os
import random
import re
import subprocess
import tempfile
import threading
import time
import wave

import numpy as np
import torch
from fastapi import FastAPI, HTTPException, Response
from pydantic import BaseModel, Field

from num2ru import numbers_to_words
from yo_restore import restore_yo
from updater import ensure_and_update, model_paths

PORT = int(os.getenv("PORT", "8000"))
MANIFEST = os.getenv("SILERO_MANIFEST", "/opt/models/manifest.json")
BAKED_DIR = os.getenv("SILERO_BAKED_DIR", "/opt/models")
VOLUME_DIR = os.getenv("SILERO_MODELS_DIR", "/models")
# 600 символов — прежний лимит детекторного синтеза: бот длиннее
# отвечал текстом, камеры ограничены 300 символами в бэкенде. Длиннее
# синтез только дольше держит очередь, а голосом это уже не слушают.
MAX_CHARS = int(os.getenv("SILERO_MAX_CHARS", "600"))
SAMPLE_RATE = 48000

# Голоса по умолчанию на язык: пустой voice в запросе означает именно
# их, а не «русский дефолт для любого текста» — иначе английская фраза
# с пустым голосом уехала бы в русскую модель и умерла пустым звуком.
DEFAULT_SPEAKERS = {"ru": os.getenv("SILERO_VOICE", "aidar"),
                    "en": "en_1", "ko": "ko_kss", "zh": "zh_huayan"}
FALLBACK_SPEAKERS = {
    "ru": ["aidar", "baya", "kseniya", "xenia", "eugene", "random"],
    "en": ["en_0", "en_1", "random"],
    "ko": ["ko_kss"],
    "zh": ["zh_huayan"],
}
# Файлы Silero-моделей по языкам в томе.
SILERO_FILES = {"ru": "v5_6_ru.pt", "en": "v3_en.pt"}
# Имена файлов голосов Piper в томе: модель и её конфиг.
PIPER_FILES = {
    "ko_kss": ("ko", "ko_KR-kss-medium.onnx"),
    "zh_huayan": ("zh", "zh_CN-huayan-medium.onnx"),
}

logging.basicConfig(level=logging.INFO,
                    format="%(asctime)s %(levelname)s %(name)s: %(message)s")
log = logging.getLogger("silero")

device = torch.device("cuda" if torch.cuda.is_available() else "cpu")
# 4 потока: синтез не должен отнимать все ядра у детектора и
# публикатора кадров на общем хосте; интонации от числа потоков нет.
torch.set_num_threads(4)

_lock = threading.Lock()          # один синтез за раз: модели не потокобезопасны при записи
# Допуск к синтезу ограничен: иначе отключившийся вызывающий всё равно
# проезжает в очередь и держит живые запросы позади себя до 60 с.
_admission = threading.BoundedSemaphore(8)
_load_locks = {}
_models = {}                      # lang -> загруженная модель (silero) или PiperVoice
_speakers = {}                    # lang -> актуальный список спикеров загруженной модели
_manifest = None


def _load_lock(lang: str) -> threading.Lock:
    return _load_locks.setdefault(lang, threading.Lock())


def _model_path(lang: str, filename: str) -> str:
    paths = model_paths(_manifest, VOLUME_DIR, lang)
    return paths[filename]


def _load_silero(lang: str, filename: str):
    with _load_lock(lang):
        if lang in _models:
            return _models[lang]
        path = _model_path(lang, filename)
        log.info("загружаю модель %s: %s -> %s", lang, path, device)
        importer = torch.package.PackageImporter(path)
        model = importer.load_pickle("tts_models", "model")
        model.to(device)
        # random не выкидываем: модель его понимает (случайный спикер
        # этого языка), а настройки бота его предлагают — выкинутый
        # random превращал голосовые ответы в текст после переключения
        # провайдера.
        speakers = [s for s in (getattr(model, "speakers", None)
                                or FALLBACK_SPEAKERS[lang])
                    if s]
        _speakers[lang] = speakers or FALLBACK_SPEAKERS[lang]
        _models[lang] = model
        return model


def _load_piper(speaker: str):
    lang, filename = PIPER_FILES[speaker]
    with _load_lock(lang):
        if lang in _models:
            return _models[lang]
        from piper import PiperVoice

        onnx = _model_path(lang, filename)
        log.info("загружаю Piper-голос %s: %s (CPU)", speaker, onnx)
        # Piper-голоса считаем на CPU даже в CUDA-образе: модели VITS
        # весят 60 МБ и фраза синтезируется быстрее, чем успевает
        # начаться разговор; GPU при этом остаётся Silero.
        voice = PiperVoice.load(onnx, config_path=onnx + ".json", use_cuda=False)
        _speakers[lang] = FALLBACK_SPEAKERS[lang]
        _models[lang] = voice
        return voice


def speakers_of(lang: str) -> list:
    if lang in _speakers:
        return _speakers[lang]
    return FALLBACK_SPEAKERS[lang]


def detect_lang(text: str) -> str:
    """Язык по письменности: считаем буквы каждой письменности."""
    counts = {"ru": 0, "en": 0, "ko": 0, "zh": 0}
    for ch in text:
        o = ord(ch)
        if 0x0400 <= o <= 0x04FF:
            counts["ru"] += 1
        elif 0xAC00 <= o <= 0xD7AF or 0x1100 <= o <= 0x11FF or 0x3130 <= o <= 0x318F:
            counts["ko"] += 1
        elif 0x4E00 <= o <= 0x9FFF or 0x3400 <= o <= 0x4DBF:
            counts["zh"] += 1
        elif "a" <= ch.lower() <= "z" and ch.isalpha():
            counts["en"] += 1
    best = max(counts, key=counts.get)
    # Цифры и пунктуация письменности не имеют: русская предобработка
    # (цифры словами) — дефолт, как и раньше.
    return best if counts[best] else "ru"


def strip_markup(text: str) -> str:
    """Убирает HTML-теги и значки списка: в речи они читаются как мусор."""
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
    while "  " in result:
        result = result.replace("  ", " ")
    while ",," in result:
        result = result.replace(",,", ",")
    return result.strip()


def _silero_pcm(model, text: str, speaker: str, lang: str) -> tuple[np.ndarray, int]:
    if lang == "ru":
        text, _ = numbers_to_words(text)
        text, _ = restore_yo(text)
        audio = model.apply_tts(
            text=text, speaker=speaker, sample_rate=SAMPLE_RATE,
            put_accent=True, put_yo=True,
            put_stress_homo=True, put_yo_homo=True)
    else:
        audio = model.apply_tts(text=text, speaker=speaker,
                                sample_rate=SAMPLE_RATE)
    samples = audio.detach().cpu().numpy().flatten()
    return np.clip(samples, -1.0, 1.0), SAMPLE_RATE


def _piper_pcm(voice, text: str) -> tuple[np.ndarray, int]:
    raw = b"".join(voice.synthesize_stream_raw(text))
    samples = np.frombuffer(raw, dtype=np.int16).astype(np.float32) / 32767.0
    return samples, voice.config.sample_rate


def synthesize(text: str, voice: str) -> tuple[np.ndarray, int, str]:
    """(PCM float, частота, язык). Бросает HTTPException с причиной."""
    # Сначала чистка: имена HTML-тегов — латиница, и короткий корейский
    # текст в <strong>...</strong> без чистки детектился как английский.
    clean = strip_markup(text)
    if not clean:
        raise HTTPException(status_code=400, detail="input is empty after cleanup")
    if len(clean) > MAX_CHARS:
        raise HTTPException(
            status_code=400,
            detail=f"текст длиннее {MAX_CHARS} символов: {len(clean)}")

    lang = detect_lang(clean)
    # Silero-модель грузим ДО проверки голоса: полный список спикеров
    # (en_0…en_117) знает только она; fallback из двух голосов отклонял
    # валидных спикеров до первой загрузки.
    if lang in SILERO_FILES:
        _load_silero(lang, SILERO_FILES[lang])
    speaker = (voice or "").strip() or DEFAULT_SPEAKERS[lang]
    # random: Silero v5/v3 спикера random в списке не держат (v4 держал),
    # а настройки бота его предлагают — разрешаем здесь случайным
    # выбором из голосов языка, иначе смена провайдера ломала бы выбор.
    if speaker == "random":
        pool = [s for s in speakers_of(lang) if s != "random"]
        if pool:
            speaker = random.choice(pool)
    known_here = speakers_of(lang)
    if speaker not in known_here:
        others = [l for l in FALLBACK_SPEAKERS
                  if l != lang and speaker in FALLBACK_SPEAKERS[l]]
        hint = f" (это голос языка {others[0]})" if others else ""
        raise HTTPException(
            status_code=400,
            detail=f"voice '{speaker}' не подходит языку {lang}{hint}; "
                   f"available for {lang}: {', '.join(known_here)}")

    with _lock:
        if lang in SILERO_FILES:
            samples, rate = _silero_pcm(
                _load_silero(lang, SILERO_FILES[lang]), clean, speaker, lang)
        else:
            samples, rate = _piper_pcm(_load_piper(speaker), clean)

    if len(samples) == 0:
        # Тишина в ответ на запрос — не «успех»: вызывающий обязан
        # увидеть причину, а не отправить пустой файл дальше.
        raise HTTPException(
            status_code=500,
            detail="синтез вернул пустой звук (текст не на языке модели?)")
    return samples, rate, lang


def _to_wav(samples: np.ndarray, rate: int) -> bytes:
    pcm = (samples * 32767.0).clip(-32768, 32767).astype(np.int16)
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(pcm.tobytes())
    return buf.getvalue()


def _transcode(wav: bytes, args: list) -> bytes:
    src = dst = None
    try:
        with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as f:
            f.write(wav)
            src = f.name
        dst = src.rsplit(".", 1)[0] + ".out"
        subprocess.run(["ffmpeg", "-y", "-loglevel", "error", "-i", src,
                        *args, dst],
                       check=True, timeout=60)
        with open(dst, "rb") as f:
            return f.read()
    finally:
        for p in (src, dst):
            if p and os.path.exists(p):
                os.unlink(p)


class SpeechReq(BaseModel):
    model: str = Field(default="silero-tts")
    input: str
    voice: str = Field(default="")
    response_format: str = Field(default="mp3")
    speed: float = Field(default=1.0)


app = FastAPI()


@app.get("/health")
def health():
    return {
        "status": "ok",
        "device": str(device),
        "ready": "ru" in _models,
        "languages": {lang: speakers_of(lang) for lang in FALLBACK_SPEAKERS},
    }


@app.post("/v1/audio/speech")
def speech(req: SpeechReq):
    if req.response_format not in ("wav", "mp3", "ogg"):
        raise HTTPException(
            status_code=400,
            detail="response_format должен быть wav, mp3 или ogg")
    if req.speed and req.speed != 1.0:
        log.info("speed=%s запрошен — у Silero нет управления темпом, игнорирую",
                 req.speed)
    text = (req.input or "").strip()
    if not text:
        raise HTTPException(status_code=400, detail="input is empty")

    # Допуск ограничен: очередь синтеза не резиновая, вызывающий с
    # таймаутом на своей стороне не должен оставлять работу позади
    # живых фраз. Полная очередь — честный 503, а не зависание.
    if not _admission.acquire(blocking=False):
        raise HTTPException(
            status_code=503,
            detail="очередь синтеза переполнена, попробуйте позже")
    t0 = time.time()
    try:
        samples, rate, lang = synthesize(text, req.voice)
    except HTTPException:
        raise
    except Exception as e:
        log.exception("синтез не удался")
        raise HTTPException(status_code=500, detail=str(e)[:300])
    finally:
        _admission.release()

    wav = _to_wav(samples, rate)
    dur = len(samples) / rate if rate else 0.0
    log.info("speech[%s]: %d chars, %.2fs audio in %.2fs (rtf %.2f)",
             lang, len(text), dur, time.time() - t0,
             (time.time() - t0) / dur if dur else 0.0)

    if req.response_format == "wav":
        return Response(wav, media_type="audio/wav")
    if req.response_format == "ogg":
        # Голосовые Telegram: OGG/Opus, моно, 48 кГц — как отдавал
        # встроенный синтез детектора.
        ogg = _transcode(wav, ["-f", "ogg", "-c:a", "libopus", "-b:a", "48k",
                               "-ar", "48000", "-ac", "1"])
        return Response(ogg, media_type="audio/ogg")
    mp3 = _transcode(wav, ["-f", "mp3", "-codec:a", "libmp3lame", "-q:a", "4"])
    return Response(mp3, media_type="audio/mpeg")


def _warm_up():
    """Прогрев русской модели до открытия порта: первый настоящий
    запрос не должен платить загрузку и сборку графов."""
    samples, _rate, _lang = synthesize("Проверка синтеза речи.",
                                       DEFAULT_SPEAKERS["ru"])
    log.info("модель ru прогрета: %.2fs аудио", len(samples) / SAMPLE_RATE)


if __name__ == "__main__":
    # Модели: сначала раскладка запечённых в том и проверка обновлений,
    # потом загрузка — обновлённые файлы должны попасть в загрузку.
    _manifest = ensure_and_update(MANIFEST, BAKED_DIR, VOLUME_DIR)
    _warm_up()
    import uvicorn

    uvicorn.run(app, host="0.0.0.0", port=PORT, log_level="info")
