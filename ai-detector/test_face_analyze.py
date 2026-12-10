"""Проверка количества качества кадра для датасета лиц.

Запуск внутри образа детектора: у него есть cv2 и numpy, которых нет
на хосте. Тест не трогает камеры и модель — только чистую функцию.
"""

import os
import unittest

import numpy as np

from recognition import face_det_size, face_probe_quality


class _Boom:
    def get(self, img):
        raise RuntimeError("onnx failed")


class StrictDetectTest(unittest.TestCase):
    def test_a_model_failure_is_raised_only_in_strict_mode(self):
        import threading

        from recognition import FaceRecognizer

        fr = FaceRecognizer.__new__(FaceRecognizer)
        fr.available = True
        fr._lock = threading.Lock()
        fr.app = _Boom()
        img = np.zeros((100, 100, 3), dtype=np.uint8)
        self.assertEqual(fr.detect(img), [])
        with self.assertRaises(RuntimeError):
            fr.detect(img, strict=True)


class FaceDetSizeTest(unittest.TestCase):
    def test_default_matches_the_existing_nvr_detector(self):
        old = os.environ.pop("FACE_DET_SIZE", None)
        try:
            self.assertEqual(face_det_size(), 640)
        finally:
            if old is not None:
                os.environ["FACE_DET_SIZE"] = old

    def test_environment_can_match_the_old_face_api(self):
        old = os.environ.get("FACE_DET_SIZE")
        os.environ["FACE_DET_SIZE"] = "1280"
        try:
            self.assertEqual(face_det_size(), 1280)
        finally:
            if old is None:
                os.environ.pop("FACE_DET_SIZE", None)
            else:
                os.environ["FACE_DET_SIZE"] = old


class FaceProbeQualityTest(unittest.TestCase):
    def test_uniform_bright_frame_has_zero_blur_and_known_brightness(self):
        img = np.full((80, 80, 3), 100, dtype=np.uint8)
        blur, brightness = face_probe_quality(img, {"x": 10, "y": 10, "w": 40, "h": 40})
        self.assertLess(blur, 1.0)
        self.assertAlmostEqual(brightness, 100.0, delta=1.0)

    def test_noisy_frame_is_less_sharp_than_uniform(self):
        rng = np.random.default_rng(7)
        img = np.full((80, 80, 3), 100, dtype=np.uint8)
        noisy = np.clip(img.astype(np.int16) + rng.integers(-60, 60, img.shape), 0, 255).astype(np.uint8)
        flat_blur, _ = face_probe_quality(img, {"x": 10, "y": 10, "w": 40, "h": 40})
        noisy_blur, _ = face_probe_quality(noisy, {"x": 10, "y": 10, "w": 40, "h": 40})
        self.assertGreater(noisy_blur, flat_blur)

    def test_empty_bbox_does_not_crash(self):
        img = np.zeros((10, 10, 3), dtype=np.uint8)
        self.assertEqual(face_probe_quality(img, {}), (0.0, 0.0))
        self.assertEqual(face_probe_quality(img, {"x": 5, "y": 5, "w": 0, "h": 5}), (0.0, 0.0))


if __name__ == "__main__":
    unittest.main()
