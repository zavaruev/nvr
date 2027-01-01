"""Тесты карточки события: рамка, увеличенный вырез и подписи."""

import io

from PIL import Image

import snapshot_card


def _jpeg(width=640, height=360, color=(40, 44, 52)):
    img = Image.new("RGB", (width, height), color)
    out = io.BytesIO()
    img.save(out, format="JPEG", quality=90)
    return out.getvalue()


def _size(data: bytes):
    return Image.open(io.BytesIO(data)).size


def test_compose_keeps_frame_size():
    out = snapshot_card.compose(
        _jpeg(),
        frame_size=(800, 448),
        objects=[{"bbox": {"x": 100, "y": 100, "w": 60, "h": 40}, "label": "номер", "focus": True}],
        lines=["31.12.2026 10:29:35 · номер", "Е764АН153 · Toyota Prius"],
    )
    assert out is not None
    assert _size(out) == (640, 360)


def test_compose_returns_source_when_nothing_to_draw():
    src = _jpeg()
    out = snapshot_card.compose(src, frame_size=(800, 448), objects=[], lines=[])
    assert out == src


def test_compose_survives_broken_input():
    assert snapshot_card.compose(b"not a jpeg") is None
    # Мусор вместо рамки не должен ломать событие.
    out = snapshot_card.compose(
        _jpeg(),
        frame_size=(800, 448),
        objects=[{"bbox": {"x": 0, "y": 0, "w": 0, "h": 0}, "label": "машина"}],
        lines=["тест"],
    )
    assert out is not None


def test_crop_is_pasted_for_focus_object():
    # Тёмный кадр, в середине — яркий прямоугольник: после compose в правом
    # верхнем углу должна появиться светлая врезка (увеличенный объект).
    img = Image.new("RGB", (640, 360), (10, 10, 10))
    for x in range(300, 340):
        for y in range(150, 180):
            img.putpixel((x, y), (250, 250, 250))
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=95)

    out = snapshot_card.compose(
        buf.getvalue(),
        frame_size=(640, 360),
        objects=[{"bbox": {"x": 300, "y": 150, "w": 40, "h": 30}, "label": "номер", "focus": True}],
        lines=["Е764АН153"],
    )
    assert out is not None
    res = Image.open(io.BytesIO(out)).convert("RGB")
    # Врезка — в правом верхнем углу; там должно быть светло от объекта.
    corner = res.crop((res.width - 120, 10, res.width - 20, 80))
    brightest = max(sum(p) for p in corner.getdata())
    assert brightest > 400, "врезка увеличенного объекта не появилась"


def test_large_object_is_not_duplicated():
    # Если объект занимает почти весь кадр, вырез не нужен.
    out = snapshot_card.compose(
        _jpeg(),
        frame_size=(640, 360),
        objects=[{"bbox": {"x": 10, "y": 10, "w": 620, "h": 340}, "label": "машина", "focus": True}],
        lines=["машина"],
    )
    assert out is not None


def test_object_caption_has_time_kind_color_and_direction():
    ev = {
        "object_class": "car",
        "confidence": 0.91,
        "timestamp": 1798789033.0,
        "metadata": {"color": "blue", "crossing": "forward"},
    }
    lines = snapshot_card.object_caption(ev)
    assert len(lines) == 2
    assert "автомобиль" in lines[0] and "0.91" in lines[0]
    assert "цвет: синий" in lines[1]
    assert "направление: вперёд" in lines[1]


def test_object_caption_without_metadata_is_short():
    lines = snapshot_card.object_caption({"object_class": "person", "confidence": 0.7})
    assert len(lines) == 1
    assert "человек" in lines[0]


def test_object_caption_has_speed_and_direction():
    # Замер скорости по двум рубежам: число и направление лежат в
    # метаданных (speed_kmh, speed_dir), а не в кадре — на карточке они
    # нужны, потому что именно её смотрят в журнале.
    lines = snapshot_card.object_caption({
        "object_class": "car",
        "confidence": 0.88,
        "metadata": {"speed_kmh": 73.4, "speed_dir": "backward"},
    })
    assert len(lines) == 2
    assert "скорость: 73 км/ч" in lines[1]
    assert "направление: назад" in lines[1]


def test_object_caption_ignores_zero_speed():
    # Ноль — замера нет (обычная детекция машины), строку не рисуем.
    lines = snapshot_card.object_caption({
        "object_class": "car",
        "confidence": 0.5,
        "metadata": {"speed_kmh": 0, "speed_dir": "forward"},
    })
    text = "\n".join(lines)
    assert "скорость" not in text
    assert "направление: вперёд" in text


def test_plate_caption_prints_plate_make_and_color():
    class Vehicle:
        make = "Toyota"
        model = "Prius"
        color = "black"
        orientation = "Front"
        year_from = 2007
        year_to = 2008

    class Probe:
        text = "Е764АН153"
        confidence = 0.86
        vehicle = Vehicle()
        vehicle_kind = "Sedan"

    lines = snapshot_card.plate_caption(Probe())
    text = "\n".join(lines)
    assert "номер" in lines[0]
    assert "Е764АН153" in text
    assert "Toyota Prius" in text
    assert "чёрный" in text
    assert "ракурс: спереди" in text
    assert "2007–2008" in text
    assert "кузов: седан" in text


def test_plate_caption_survives_missing_attributes():
    class Probe:
        text = "А001АА77"
        confidence = 0.5
        vehicle = None
        vehicle_kind = None

    lines = snapshot_card.plate_caption(Probe())
    assert lines[0].endswith("номер · 0.50")
    assert lines[1] == "А001АА77"
    assert len(lines) == 2


def test_face_caption_has_score():
    class Probe:
        det_score = 0.93

    lines = snapshot_card.face_caption(Probe())
    assert lines == [lines[0]]
    assert "лицо" in lines[0] and "0.93" in lines[0]
