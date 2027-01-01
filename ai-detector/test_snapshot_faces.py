"""Тесты поиска лиц на снимке события и сопоставления по векторам."""

import io

from PIL import Image

import snapshot_faces


class _Probe:
    def __init__(self, bbox, embedding):
        self.bbox = bbox
        self.embedding = embedding


class _FakeFaceRec:
    def __init__(self, probes):
        self.probes = probes
        self.calls = 0

    def detect(self, img):
        self.calls += 1
        return self.probes


def _jpeg(width=640, height=360):
    img = Image.new("RGB", (width, height), (30, 30, 30))
    out = io.BytesIO()
    img.save(out, format="JPEG", quality=90)
    return out.getvalue()


def test_cosine():
    assert abs(snapshot_faces.cosine([1, 0], [1, 0]) - 1.0) < 1e-9
    assert abs(snapshot_faces.cosine([1, 0], [0, 1])) < 1e-9
    assert snapshot_faces.cosine([], [1]) == 0.0
    assert snapshot_faces.cosine([0, 0], [1, 1]) == 0.0


def test_match_faces_picks_similar():
    # Лицо события — второй человек на снимке: рамка должна уйти на него.
    faces = [
        {"bbox": {}, "embedding": [1.0, 0.0]},
        {"bbox": {}, "embedding": [0.0, 1.0]},
    ]
    assert snapshot_faces.match_faces([[0.1, 1.0]], faces) == [1]


def test_match_faces_does_not_reuse_one_face():
    # Два лица события и два лица на снимке: одному человеку — одна рамка.
    faces = [
        {"bbox": {}, "embedding": [1.0, 0.0]},
        {"bbox": {}, "embedding": [0.9, 0.1]},
    ]
    out = snapshot_faces.match_faces([[1.0, 0.0], [0.95, 0.05]], faces)
    assert sorted(out) == [0, 1]


def test_match_faces_below_threshold_gives_none():
    # Посторонний человек на снимке не должен получать рамку «лицо».
    faces = [{"bbox": {}, "embedding": [1.0, 0.0]}]
    assert snapshot_faces.match_faces([[0.0, 1.0]], faces) == [None]


def test_faces_on_snapshot_converts_to_fractions():
    rec = _FakeFaceRec([_Probe({"x": 320.0, "y": 90.0, "w": 64.0, "h": 72.0},
                               [1.0, 0.0])])
    faces = snapshot_faces.faces_on_snapshot(_jpeg(640, 360), rec)
    assert rec.calls == 1
    assert faces and len(faces) == 1
    box = faces[0]["bbox"]
    # Пиксели снимка переводятся в доли кадра: карточка ждёт именно их.
    assert abs(box["x"] - 0.5) < 1e-6
    assert abs(box["w"] - 0.1) < 1e-6
    assert abs(box["y"] - 0.25) < 1e-6
    assert abs(box["h"] - 0.2) < 1e-6


def test_faces_on_snapshot_survives_bad_input():
    assert snapshot_faces.faces_on_snapshot(b"not a jpeg", _FakeFaceRec([])) is None
    assert snapshot_faces.faces_on_snapshot(_jpeg(), None) is None
    assert snapshot_faces.faces_on_snapshot(b"", _FakeFaceRec([])) is None
