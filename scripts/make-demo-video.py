"""Собирает короткое демо-видео со звуком из снимков и синтеза речи.

Зачем скрипт, а не ручная команда: ролик пересобирается при каждом
изменении интерфейса, а склейка «слайд + озвучка» состоит из десятка
шагов (синтез, кодирование, конкатенация), в которых легко ошибиться.

Запускается ВНУТРИ контейнера ai-detector: там ffmpeg с libx264 и модель
синтеза. На хосте браузера и ffmpeg нет.

Использование (пути монтируются с хоста):

    python3 make-demo-video.py /slides /nats 2>/tmp/demo.log

Слайды передаются списком в SLIDES вида «файл|текст озвучки». Вместо
текста можно указать «file:/путь/к/записи.ogg» — тогда слайд звучит
готовой записью (например, фразой, распознанной с камеры), а не синтезом.
"""

import asyncio
import base64
import json
import os
import shutil
import subprocess
import sys

import nats

NATS_URL = os.getenv("NATS_URL", "nats://nats:4222")
VOICE = os.getenv("DEMO_VOICE", "aidar")
OUT = os.getenv("DEMO_OUT", "/video/nvr-telegram-bot.mp4")
WORK = os.getenv("DEMO_WORK", "/tmp/demo-video")

# Ширина слайда: 1280 — достаточно для README и не тяжело для превью.
WIDTH = int(os.getenv("DEMO_WIDTH", "1280"))
HEIGHT = int(os.getenv("DEMO_HEIGHT", "800"))


async def speak(nc, text: str, path: str) -> None:
    """Синтезирует фразу в OGG/Opus и сохраняет файл."""
    msg = await nc.request("ai.tts.speak", json.dumps(
        {"text": text, "voice": VOICE}).encode(), timeout=180)
    reply = json.loads(msg.data.decode())
    if reply.get("error"):
        raise RuntimeError(f"синтез: {reply['error']}")
    audio = base64.b64decode(reply["audio"])
    with open(path, "wb") as f:
        f.write(audio)
    print(f"  озвучено {reply.get('duration', 0):.1f} с → {path}")


def slide_video(image: str, audio: str, out: str) -> None:
    """Собирает видео из неподвижного слайда и озвучки."""
    # Паддинг, а не обрезка: на снимке не должно пропасть название страницы
    # или строка статуса. Фон — цвет интерфейса.
    vf = (
        f"scale={WIDTH}:{HEIGHT}:force_original_aspect_ratio=decrease,"
        f"pad={WIDTH}:{HEIGHT}:(ow-iw)/2:(oh-ih)/2:color=0x0f1117,"
        "format=yuv420p"
    )
    cmd = [
        "ffmpeg", "-y", "-v", "error",
        "-loop", "1", "-i", image,
        "-i", audio,
        "-vf", vf,
        "-c:v", "libx264", "-tune", "stillimage", "-r", "25",
        "-c:a", "aac", "-b:a", "128k", "-ar", "44100",
        "-shortest", out,
    ]
    subprocess.run(cmd, check=True)


def concat(parts: list[str], out: str) -> None:
    """Склеивает части без перекодирования."""
    listfile = os.path.join(WORK, "list.txt")
    with open(listfile, "w", encoding="utf-8") as f:
        for p in parts:
            f.write(f"file '{p}'\n")
    subprocess.run([
        "ffmpeg", "-y", "-v", "error",
        "-f", "concat", "-safe", "0", "-i", listfile,
        "-c", "copy", "-movflags", "+faststart", out,
    ], check=True)


async def main() -> None:
    slides = [s for s in os.getenv("SLIDES", "").split(";;") if s.strip()]
    if not slides:
        print("SLIDES пуст: нужен список «файл|текст;;файл|текст»", file=sys.stderr)
        sys.exit(1)

    os.makedirs(WORK, exist_ok=True)
    os.makedirs(os.path.dirname(OUT), exist_ok=True)

    nc = await nats.connect(NATS_URL)
    parts = []
    try:
        for i, item in enumerate(slides, 1):
            image, text = item.split("|", 1)
            image = image.strip()
            print(f"слайд {i}: {os.path.basename(image)}")
            audio = os.path.join(WORK, f"v{i}.ogg")
            part = os.path.join(WORK, f"s{i}.mp4")
            if text.strip().startswith("file:"):
                # Готовая запись вместо синтеза: так в демо попадает голос
                # с камеры, а не только голос синтезатора.
                src = text.strip()[len("file:"):].strip()
                shutil.copyfile(src, audio)
                print(f"  звук из файла {src} → {audio}")
            else:
                await speak(nc, text.strip(), audio)
            slide_video(image, audio, part)
            parts.append(part)
        await nc.drain()
    finally:
        if not nc.is_closed:
            await nc.close()

    concat(parts, OUT)
    size = os.path.getsize(OUT)
    print(f"готово: {OUT} ({size // 1024} КБ)")


if __name__ == "__main__":
    asyncio.run(main())
