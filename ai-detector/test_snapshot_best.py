"""Проверки выбора самого резкого снимка события.

Без камеры и без NATS: на вход идут готовые JPEG в base64, как их присылает
публикатор. Проверяем главное — что из серии выбирается чёткий кадр, а не
первый попавшийся, и что оценка идёт по области объекта.
"""

import base64
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import cv2
import numpy as np

import snapshot_best


def _jpeg_b64(img: np.ndarray, quality: int = 85) -> str:
    ok, buf = cv2.imencode(".jpg", img, [int(cv2.IMWRITE_JPEG_QUALITY), quality])
    assert ok
    return base64.b64encode(buf.tobytes()).decode("ascii")


def _scene() -> np.ndarray:
    """Кадр с мелкой текстурой: «объект» и «фон» из полос разной частоты."""
    h, w = 240, 320
    img = np.zeros((h, w, 3), dtype=np.uint8)
    # Фон — редкая сетка (почти не даёт лапласиана).
    img[:, :] = 90
    for x in range(0, w, 40):
        cv2.line(img, (x, 0), (x, h), (110, 110, 110), 1)
    # Объект — частый узор в центре: на резком кадре даёт высокую дисперсию.
    for x in range(100, 260, 4):
        cv2.line(img, (x, 60), (x, 180), (230, 230, 230), 1)
    for y in range(60, 180, 4):
        cv2.line(img, (100, y), (260, y), (230, 230, 230), 1)
    return img


class TestSnapshotSharpness(unittest.TestCase):
    def test_sharp_frame_scores_higher_than_blurred(self):
        sharp = _jpeg_b64(_scene())
        blurred = _jpeg_b64(cv2.GaussianBlur(_scene(), (15, 15), 0))
        s_sharp = snapshot_best.sharpness(sharp)
        s_blur = snapshot_best.sharpness(blurred)
        self.assertGreater(s_sharp, s_blur * 3,
                           f"резкий {s_sharp:.0f} должен быть заметно выше смазанного {s_blur:.0f}")

    def test_pick_returns_sharpest_not_first(self):
        blurred = _jpeg_b64(cv2.GaussianBlur(_scene(), (15, 15), 0))
        sharp = _jpeg_b64(_scene())
        blurred2 = _jpeg_b64(cv2.GaussianBlur(_scene(), (9, 9), 0))
        picked = snapshot_best.pick_sharpest([blurred, sharp, blurred2])
        self.assertEqual(picked, sharp)

    def test_pick_returns_first_when_equal(self):
        # При равной резкости лучше первый кадр: он ближе к моменту события.
        same = _jpeg_b64(_scene())
        other = _jpeg_b64(_scene())
        self.assertEqual(snapshot_best.pick_sharpest([same, other]), same)

    def test_pick_empty_list(self):
        self.assertIsNone(snapshot_best.pick_sharpest([]))
        self.assertIsNone(snapshot_best.pick_sharpest(["", None]))  # type: ignore[list-item]

    def test_sharpness_of_garbage_is_zero(self):
        self.assertEqual(snapshot_best.sharpness("не jpeg"), 0.0)
        self.assertEqual(snapshot_best.sharpness(base64.b64encode(b"abc").decode()), 0.0)

    def test_region_limits_scoring(self):
        # Кадр A — чёткий, кадр B — размыт целиком. Область объекта должна
        # заставлять выбирать A независимо от порядка кадров в серии.
        frame = _scene()
        sharp = _jpeg_b64(frame)
        blurred = _jpeg_b64(cv2.GaussianBlur(frame, (15, 15), 0))
        h, w = frame.shape[:2]
        box = {"x": 100 / w, "y": 60 / h, "w": 160 / w, "h": 120 / h}
        self.assertEqual(snapshot_best.pick_sharpest([blurred, sharp], box), sharp)
        self.assertEqual(snapshot_best.pick_sharpest([sharp, blurred], box), sharp)

    def test_largest_region(self):
        regions = [
            {"bbox": {"x": 0.1, "y": 0.1, "w": 0.05, "h": 0.05}},
            {"bbox": {"x": 0.2, "y": 0.3, "w": 0.4, "h": 0.5}},
            {"object_class": "car"},
        ]
        self.assertEqual(snapshot_best.largest_region(regions),
                         {"x": 0.2, "y": 0.3, "w": 0.4, "h": 0.5})
        self.assertIsNone(snapshot_best.largest_region([]))
        self.assertIsNone(snapshot_best.largest_region(None))


if __name__ == "__main__":
    unittest.main()
