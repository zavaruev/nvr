"""Тесты синтеза речи: подготовка текста и упаковка звука.

Модель здесь не загружается (сотни мегабайт и долгий первый старт).
Проверяется то, что ломается тихо: разметка в речи и формат файла.
Если OGG окажется не Opus, Telegram отклонит голосовое с невнятной
ошибкой, и разговор останется без ответа.

Запуск: python3 test_tts.py
"""
import os
import subprocess
import sys

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import tts

failures = []


def check(name, condition, detail=""):
    if condition:
        print(f"  ok   {name}")
    else:
        print(f"  FAIL {name} {detail}")
        failures.append(name)


print("== чистка текста ==")
check(
    "убирает HTML-теги",
    tts.strip_markup("<b>Двор</b>: 5 человек") == "Двор: 5 человек",
    tts.strip_markup("<b>Двор</b>: 5 человек"),
)
check(
    "значок списка становится паузой",
    tts.strip_markup("• первое\n• второе") == ", первое\n, второе",
    tts.strip_markup("• первое\n• второе"),
)
check("звёздочки убраны", "*важно*" not in tts.strip_markup("*важно*"))
check(
    "двойные запятые схлопнуты",
    ",, " not in tts.strip_markup("• • пункт"),
    tts.strip_markup("• • пункт"),
)

print("== упаковка звука ==")
rate = 48000
pcm = (np.sin(np.arange(rate) * 2 * np.pi * 440 / rate) * 8000).astype(np.int16)
ogg = tts.encode_ogg_opus(pcm, rate)

check("файл не пустой", len(ogg) > 1000, f"байт: {len(ogg)}")
check("это OGG", ogg[:4] == b"OggS", ogg[:4])

# Главное: внутри OGG должен быть Opus. Telegram принимает голосовое
# только в этом кодеке.
proc = subprocess.run(
    ["ffprobe", "-v", "error", "-show_entries", "stream=codec_name",
     "-of", "default=nw=1:nk=1", "-"],
    input=ogg, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
)
codec = (proc.stdout or b"").decode().strip()
check("кодек opus", codec == "opus", codec or (proc.stderr or b"").decode()[:200])

print("== пределы ==")
recognizer = tts.SpeechSynthesizer()
try:
    recognizer.synthesize("привет")
    check("без модели синтез отвергнут", False)
except RuntimeError as e:
    check("без модели синтез отвергнут", "не загружен" in str(e), str(e))

recognizer._model = object()  # имитируем загруженную модель
try:
    recognizer.synthesize("а" * (tts.MAX_CHARS + 1))
    check("длинный текст отвергнут", False)
except ValueError as e:
    check("длинный текст отвергнут", "длиннее" in str(e), str(e))

audio, duration = recognizer.synthesize("")
check("пустой текст — пустой звук", audio == b"" and duration == 0.0)


print("== пустой результат модели ==")


class _EmptyTensor:
    """Ответ модели без звука: та же цепочка detach/cpu/numpy."""

    def detach(self):
        return self

    def cpu(self):
        return self

    def numpy(self):
        return np.zeros(0, dtype=np.float32)


class _EmptyModel:
    def apply_tts(self, text, speaker, sample_rate):
        return _EmptyTensor()


recognizer._model = _EmptyModel()
try:
    recognizer.synthesize("This area is guarded, please leave")
    check("пустой звук модели — ошибка, а не пустой успех", False)
except ValueError as e:
    check("пустой звук модели — ошибка, а не пустой успех",
          "пустой звук" in str(e), str(e))

print()
if failures:
    print(f"провалено: {len(failures)}")
    for name in failures:
        print(f"  - {name}")
    sys.exit(1)
print("все проверки пройдены")
