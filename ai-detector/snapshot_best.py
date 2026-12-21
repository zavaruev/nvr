"""Выбор самого резкого снимка из нескольких кадров события.

Зачем модуль. Снимок события берётся не в тот же миг, когда был кадр детекции,
а примерно через секунду: детекция идёт пакетами, потом запрос к публикатору,
ответ камеры. За эту секунду машина проезжает несколько метров, и на снимке
она смазана — в журнале это выглядит как «размытые снимки».

Замер по записи камеры 192.168.1.34 (21.12.2026): резкость области машины
(дисперсия лапласиана) на соседних кадрах отличается в 2–5 раз — от 60 до
4600. Значит, достаточно взять несколько кадров подряд и выбрать самый
чёткий: по HTTP на OpenIPC снимок занимает 0,05–0,2 с, то есть три кадра
стоят меньше половины секунды.

Модуль отдельный, чтобы выбор проверялся тестом без NATS и без камеры: на
вход идут готовые JPEG в base64, как их присылает публикатор.
"""

from __future__ import annotations

import base64

import cv2
import numpy as np

# Минимальный размер области, по которой считаем резкость, пикселей.
#
# Объект у самого края кадра даёт вырез в десяток пикселей, и дисперсия
# лапласиана на нём — шум: кадр с «лучшей» резкостью оказывался бы выбран
# случайно. Такой вырез заменяется всем кадром.
MIN_REGION_PX = 16


def sharpness(jpeg_b64: str, region: dict | None = None) -> float:
    """Резкость снимка по дисперсии лапласиана: больше — чётче.

    Считается по области объекта, а не по всему кадру. Фон почти не меняется,
    и его текстура перекрывает разницу между смазанным и чётким объектом: на
    той же записи разброс по всему кадру был 793–883, а по области машины —
    60–4600. Без области выбор лучшего кадра превращался бы в выбор
    случайного.

    region — рамка в долях кадра (0..1), как bbox события: x, y, w, h.
    0.0 — JPEG не разобран или пустой кадр.
    """
    try:
        raw = base64.b64decode(jpeg_b64)
    except Exception:
        return 0.0
    arr = np.frombuffer(raw, np.uint8)
    img = cv2.imdecode(arr, cv2.IMREAD_GRAYSCALE)
    if img is None or img.size == 0:
        return 0.0

    crop = img
    if region:
        h, w = img.shape[:2]
        x1 = max(0, int(float(region.get("x") or 0) * w))
        y1 = max(0, int(float(region.get("y") or 0) * h))
        x2 = min(w, int((float(region.get("x") or 0) + float(region.get("w") or 0)) * w))
        y2 = min(h, int((float(region.get("y") or 0) + float(region.get("h") or 0)) * h))
        if x2 - x1 >= MIN_REGION_PX and y2 - y1 >= MIN_REGION_PX:
            crop = img[y1:y2, x1:x2]

    try:
        return float(cv2.Laplacian(crop, cv2.CV_64F).var())
    except Exception:
        return 0.0


def largest_region(regions: list[dict] | None) -> dict | None:
    """Самая крупная рамка из списка объектов кадра.

    Берём именно крупную: она даёт больше пикселей на оценку резкости, а мелкий
    объект у края кадра — почти шум.
    """
    best = None
    best_area = 0.0
    for item in regions or []:
        box = (item or {}).get("bbox") or {}
        try:
            area = float(box.get("w") or 0) * float(box.get("h") or 0)
        except (TypeError, ValueError):
            continue
        if area > best_area:
            best_area = area
            best = box
    return best


def pick_sharpest(shots: list[str], region: dict | None = None) -> str | None:
    """Самый резкий снимок из серии; при равенстве — первый.

    Первый при равенстве важен: он ближе всего к моменту события, а при
    одинаковой резкости лучше именно он.
    """
    best = None
    best_score = -1.0
    for shot in shots or []:
        if not shot:
            continue
        score = sharpness(shot, region)
        if score > best_score:
            best_score = score
            best = shot
    return best
