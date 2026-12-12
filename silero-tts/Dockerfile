# Синтез речи отдельным сервисом: Silero (ru/en) + Piper (ko/zh).
#
# База и индекс torch выбираются при сборке, как у ai-detector: по
# умолчанию — CUDA-вариант для машин с видеокартой NVIDIA (установка
# ставит его сам, когда карту находит). Для машины без карты сборка
# делается CPU-вариантом:
#   TTS_BASE_IMAGE=ubuntu:24.04 \
#   TTS_TORCH_INDEX_URL=https://download.pytorch.org/whl/cpu \
#   docker compose build silero-tts
# Синтез фразы занимает доли секунды на GPU и считанные секунды на
# процессоре — для озвучки уведомлений оба варианта приемлемы.
ARG BASE_IMAGE=nvidia/cuda:12.6.2-cudnn-runtime-ubuntu22.04
ARG TORCH_INDEX_URL=https://download.pytorch.org/whl/cu126
FROM ${BASE_IMAGE}

# Переобъявление после FROM: глобальный ARG иначе не виден в RUN ниже
# и pip получил пустой --index-url.
ARG TORCH_INDEX_URL

ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    PATH=/opt/venv/bin:$PATH \
    PORT=8000 \
    SILERO_MANIFEST=/opt/models/manifest.json \
    SILERO_BAKED_DIR=/opt/models \
    SILERO_MODELS_DIR=/models

WORKDIR /app

# Python из дистрибутива (3.10 в ubuntu:22.04): piper-phonemize для
# Piper-голосов собран только до Python 3.11, поэтому база — 22.04,
# а не 24.04. Рядом ffmpeg (упаковка ogg/mp3) и espeak-ng
# (фонетизация Piper для ko/zh). Зависимости — в venv: системный pip
# старой базы флага --break-system-packages ещё не знает.
RUN apt-get update && apt-get install -y --no-install-recommends \
        python3 python3-venv \
        ffmpeg espeak-ng espeak-ng-data ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && python3 -m venv /opt/venv

# torch из выбранного индекса: CUDA-сборка по умолчанию.
RUN pip install --no-cache-dir \
    --index-url ${TORCH_INDEX_URL} torch

RUN pip install --no-cache-dir \
    fastapi "uvicorn[standard]" pydantic numpy "piper-tts==1.2.0" \
    num2words pymorphy3

COPY server.py updater.py num2ru.py yo_restore.py test_updater.py /app/
COPY models.json /opt/models/manifest.json

# Модели запечены в образ и сверены по хэшам манифеста: сервис стартует
# без сети, а в томе updater при старте проверит обновления у издателей.
RUN python3 /app/updater.py --bake /opt/models

# Информационная проверка при сборке (не валит сборку: без видеокарты
# CUDA покажет None, и сервис продолжит на процессоре).
RUN python -c "import torch; print('torch', torch.__version__, '| cuda build:', torch.version.cuda)" || true

EXPOSE 8000

HEALTHCHECK --interval=30s --timeout=10s --retries=3 --start-period=120s \
    CMD python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8000/health', timeout=5)" || exit 1

CMD ["python3", "server.py"]
