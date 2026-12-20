"""Тесты вырезки лица для эталонного снимка справочника.

Зачем эталон — кроп, а не кадр: в справочнике лиц у нас лежали полные кадры
камер, где лицо занимает 20–100 пикселей. По такому «эталону» оператору не
понять, кого он назвал, а распознавание упирается в размер лица. Теперь
детектор отдаёт вырезанное лицо с запасом вокруг, и именно оно сохраняется
эталоном.

Запас нужен не для красоты: плотно обрезанное выровненное лицо (norm_crop)
SCRFD повторно не находит, а бэкенд пересчитывает вектор по эталонному
снимку. С запасом в сторону лица детектор находит его снова.

Модель здесь не нужна: проверяется только геометрия вырезки.
"""
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import cv2
import numpy as np

from recognition import FaceProbe, FaceRecognizer

failures = []


def check(name, cond, extra=""):
    if cond:
        print(f"  OK   {name} {extra}")
    else:
        print(f"  FAIL {name} {extra}")
        failures.append(name)


def decode(jpeg: bytes):
    if not jpeg:
        return None
    return cv2.imdecode(np.frombuffer(jpeg, np.uint8), cv2.IMREAD_COLOR)


print("\n=== Вырезка лица ===")

# Объект без загрузки insightface: crop_face работает только с numpy и bbox.
rec = FaceRecognizer.__new__(FaceRecognizer)
img = np.full((1080, 1920, 3), 120, dtype=np.uint8)

# Лицо 80x100 в центре кадра. Сторона кропа = 100 * (1 + 2*1.0) = 300.
probe = FaceProbe(embedding=[], bbox={"x": 900, "y": 450, "w": 80, "h": 100}, det_score=0.7)
crop = decode(rec.crop_face(img, probe))
check("кроп получен", crop is not None)
if crop is not None:
    check("кроп квадратный", abs(crop.shape[0] - crop.shape[1]) <= 1, str(crop.shape))
    check("сторона по запасу 1.0", abs(crop.shape[0] - 300) <= 2, str(crop.shape))

# Лицо в самом углу: кроп обрезается границей кадра и не падает.
probe_corner = FaceProbe(embedding=[], bbox={"x": 0, "y": 0, "w": 60, "h": 70}, det_score=0.6)
corner = decode(rec.crop_face(img, probe_corner))
check("у края кадра кроп есть", corner is not None)
if corner is not None:
    check("у края не выходит за кадр", corner.shape[0] <= 1080 and corner.shape[1] <= 1920,
          str(corner.shape))

# Пустая рамка — пустой результат, а не исключение.
empty = FaceProbe(embedding=[], bbox={"x": 0, "y": 0, "w": 0, "h": 0}, det_score=0.0)
check("нулевая рамка — пусто", rec.crop_face(img, empty) == b"")

# Крошечный кадр: сторона меньше 8 пикселей — резать нечего.
tiny = np.zeros((4, 4, 3), dtype=np.uint8)
check("крошечный кадр — пусто", rec.crop_face(tiny, probe) == b"")

# Лицо у правого края: квадрат упирается в границу.
probe_right = FaceProbe(embedding=[], bbox={"x": 1850, "y": 500, "w": 60, "h": 60}, det_score=0.6)
right = decode(rec.crop_face(img, probe_right))
check("у правого края кроп есть", right is not None)
if right is not None:
    check("у правого края не выходит за кадр", right.shape[1] <= 1920, str(right.shape))

print()
if failures:
    print(f"ПРОВАЛЕНО: {len(failures)} — {', '.join(failures)}")
    sys.exit(1)
print("все проверки пройдены")
