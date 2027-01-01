"""Проверка, что на снимке события ещё виден объект, из-за которого оно записано.

Зачем модуль отдельный. Снимок события берётся из основного потока отдельным
запросом к публикатору и приходит через секунды после кадра детекции: пока
идёт рукопожатие RTSP и пока снимок ждёт свободный слот, машина успевает
уехать. В событие попадал кадр, на котором объекта уже нет, хотя событие
записано именно из-за него.

Проверить это можно только повторной детекцией по самому снимку. Здесь —
только арифметика над рамками: ни numpy, ни моделей, поэтому правила
проверки тестируются без загрузки весов (см. test_snapshot_verify.py).
"""

# По каким классам искать на снимке объект события.
#
# Лицо и номер сами по себе моделью объектов не детектируются: на снимке
# ищем «родителя» — человека для лица и машину для номера. Сравнивать рамку
# лица с рамкой человека напрямую бессмысленно (площади разные), поэтому
# ниже дополнительно работает проверка «центр попал внутрь».
_PARENT_CLASSES = {
    "face": ("person",),
    "plate": ("car", "truck", "bus", "motorcycle", "bicycle"),
}


def parent_classes(object_class: str) -> tuple[str, ...]:
    """Классы, по которым искать объект события на снимке.

    Для обычных объектов это он сам: `car` ищем как `car`. Для лиц и
    номеров — класс-родитель, потому что собственных классов у них в модели
    объектов нет.
    """
    return _PARENT_CLASSES.get(object_class, (object_class,))


def to_fraction(bbox: dict | None, frame_size: tuple[int, int] | None) -> dict | None:
    """Переводит рамку из пикселей кадра детекции в доли кадра (0..1).

    Доли нужны потому, что снимок события — другого разрешения (основной
    поток, 1920 px), чем кадр детекции (субпоток). Сравнивать пиксели
    напрямую нельзя, а доли сохраняются при любом масштабе.

    None — рамки нет или она вырождена: сравнивать нечего.
    """
    if not bbox or not frame_size:
        return None
    try:
        frame_w, frame_h = float(frame_size[0]), float(frame_size[1])
        x = float(bbox.get("x") or 0)
        y = float(bbox.get("y") or 0)
        w = float(bbox.get("w") or 0)
        h = float(bbox.get("h") or 0)
    except (TypeError, ValueError):
        return None
    if frame_w <= 0 or frame_h <= 0 or w <= 0 or h <= 0:
        return None
    return {"x": x / frame_w, "y": y / frame_h,
            "w": w / frame_w, "h": h / frame_h}


def bbox_iou(a: dict, b: dict) -> float:
    """Доля пересечения двух рамок (Intersection over Union), 0..1."""
    ax2, ay2 = a["x"] + a["w"], a["y"] + a["h"]
    bx2, by2 = b["x"] + b["w"], b["y"] + b["h"]
    inter_w = min(ax2, bx2) - max(a["x"], b["x"])
    inter_h = min(ay2, by2) - max(a["y"], b["y"])
    if inter_w <= 0 or inter_h <= 0:
        return 0.0
    inter = inter_w * inter_h
    union = a["w"] * a["h"] + b["w"] * b["h"] - inter
    return inter / union if union > 0 else 0.0


def bbox_center_inside(outer: dict, inner: dict) -> bool:
    """Лежит ли центр `inner` внутри `outer`.

    Нужно для лиц и номеров: их рамка значительно меньше рамки человека или
    машины, и по IoU они совпадут только при почти полном наложении. Зато
    центр лица внутри человека — надёжный признак, что человек на снимке
    тот самый.
    """
    cx = inner["x"] + inner["w"] / 2
    cy = inner["y"] + inner["h"] / 2
    return (outer["x"] <= cx <= outer["x"] + outer["w"]
            and outer["y"] <= cy <= outer["y"] + outer["h"])


def center_of(bbox: dict) -> dict:
    """Центр рамки в тех же единицах, в каких пришла рамка (доли кадра)."""
    return {"x": bbox["x"] + bbox["w"] / 2, "y": bbox["y"] + bbox["h"] / 2}


def _point_in_polygon(point: dict, polygon: list) -> bool:
    """Трассировка луча: точка внутри многоугольника.

    Своя, а не из detection_config: там модуль тянет psycopg2, а проверку
    снимка держат без внешних зависимостей — её тесты гоняют без детектора
    и базы. Алгоритм тот же (см. detection_config.point_in_polygon).
    """
    x, y = point["x"], point["y"]
    inside = False
    n = len(polygon)
    for i in range(n):
        x1, y1 = polygon[i]["x"], polygon[i]["y"]
        x2, y2 = polygon[(i + 1) % n]["x"], polygon[(i + 1) % n]["y"]
        if (y1 > y) != (y2 > y):
            xin = (x2 - x1) * (y - y1) / (y2 - y1 + 1e-12) + x1
            if x < xin:
                inside = not inside
    return inside


def in_ignore_zone(bbox: dict | None, zones) -> bool:
    """Лежит ли центр рамки в одной из чёрных зон камеры.

    Зоны приходят из настроек детекции в долях кадра — в тех же единицах,
    что и рамки found на снимке. Нужно для карточки события: машина,
    припаркованная в чёрной зоне, на снимке есть, но событием не является,
    и обводить её вместо настоящей машины — обманывать оператора.
    """
    if not bbox or not zones:
        return False
    point = center_of(bbox)
    for zone in zones or ():
        # Некорректную зону (меньше трёх точек) не учитываем — как и в
        # настройках детекции, где такая зона не ограничивает ничего.
        if len(zone) >= 3 and _point_in_polygon(point, zone):
            return True
    return False


def pick_focus(object_class: str | None, expected_bbox: dict | None,
               found: list[dict], min_iou: float = 0.1) -> int | None:
    """Индекс объекта на снимке, который и есть объект события.

    Рамка события снята на кадре детекции, а снимок — заметно позже: объект
    успевает сдвинуться, а иногда и уехать, и на снимке остаётся чужая
    машина (например, припаркованная в чёрной зоне). Поэтому мало найти
    объект того же класса — нужно найти его на том же месте:

      1. тот же класс и пересечение рамок (IoU) или центр ожидаемой рамки
         внутри найденной;
      2. если такого нет, но объект нужного класса на снимке один — это он
         (у основного и субпотока камеры бывает разный угол обзора, и доли
         кадра тогда не совпадают);
      3. иначе None: чью рамку рисовать — непонятно, а рамка на чужом
         объекте хуже, чем никакой.
    """
    wanted = parent_classes(str(object_class or ""))
    candidates = [i for i, box in enumerate(found or ())
                  if box.get("object_class") in wanted and box.get("bbox")]
    if not candidates:
        return None
    if not expected_bbox:
        return candidates[0] if len(candidates) == 1 else None

    best, best_iou = None, 0.0
    for i in candidates:
        iou = bbox_iou(expected_bbox, found[i]["bbox"])
        if iou > best_iou:
            best, best_iou = i, iou
    if best is not None and best_iou >= min_iou:
        return best
    for i in candidates:
        if bbox_center_inside(found[i]["bbox"], expected_bbox):
            return i
    if len(candidates) == 1:
        return candidates[0]
    return None


def keeps_object(expected: list[dict], found: list[dict],
                 min_iou: float = 0.1, ignore_position: bool = False) -> bool:
    """Остался ли на снимке хотя бы один объект события.

    expected — рамки объектов события в долях кадра;
    found    — всё, что нашлось на снимке, в тех же долях.

    Порог IoU низкий намеренно. Между кадром детекции и снимком проходит
    несколько секунд, объект успевает сместиться, и требовать высокого
    совпадения значило бы отбрасывать правильные снимки. Задача проверки
    обратная: отсечь кадр, где объекта нет ВООБЩЕ.

    ignore_position — сравнивать только класс, без положения. Нужно, когда
    снимок сделан с другого потока: у основного и субпотока камеры бывает
    разное соотношение сторон и угол обзора, поэтому доли кадра не совпадают
    и проверка по месту даёт промах на ровном месте. В этом режиме ответ
    «есть ли объект этого класса хоть где-то» — достаточный: событие
    записано из-за объекта, и человек или машина на снимке должны быть.
    """
    for exp in expected:
        wanted = parent_classes(str(exp.get("object_class") or ""))
        for box in found:
            if box.get("object_class") not in wanted:
                continue
            if ignore_position:
                return True
            if bbox_iou(exp["bbox"], box["bbox"]) >= min_iou:
                return True
            if bbox_center_inside(box["bbox"], exp["bbox"]):
                return True
    return False
